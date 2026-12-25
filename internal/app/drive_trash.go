package app

import (
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// driveTrashRetention is how long deleted drive items stay restorable in the recycle bin.
const driveTrashRetention = 30 * 24 * time.Hour

// ownedDriveNodeLocked loads a node the user owns, trashed or not.
func (a *App) ownedDriveNodeLocked(id string, user authUser) (DriveNode, []DriveNode, error) {
	if !isUploadID(id) {
		return DriveNode{}, nil, errDriveNotFound
	}
	chain, err := a.driveChainLocked(id)
	if err != nil {
		return DriveNode{}, nil, err
	}
	node := chain[len(chain)-1]
	if node.Owner != user.Username {
		return DriveNode{}, nil, errDriveNotFound
	}
	return node, chain, nil
}

func (a *App) trashDriveNode(w http.ResponseWriter, user authUser, id string) {
	a.mu.Lock()
	wasShared, err := func() (bool, error) {
		node, chain, err := a.ownedDriveNodeLocked(id, user)
		if err != nil {
			return false, err
		}
		if chainTrashed(chain) {
			return false, errDriveNotFound
		}
		_, err = a.db.Exec(`UPDATE drive_nodes SET trashed_at = ? WHERE id = ?`, time.Now().UTC().Format(time.RFC3339Nano), node.ID)
		return node.sharedEffective(), err
	}()
	a.mu.Unlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	a.publishDriveRemoval(user, wasShared)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) purgeDriveNode(w http.ResponseWriter, user authUser, id string) {
	a.mu.Lock()
	stored, wasShared, err := func() ([]string, bool, error) {
		node, chain, err := a.ownedDriveNodeLocked(id, user)
		if err != nil {
			return nil, false, err
		}
		stored, err := a.purgeDriveSubtreesLocked([]string{node.ID})
		return stored, node.sharedEffective() && !chainTrashed(chain), err
	}()
	a.mu.Unlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	a.removeDriveFiles(stored)
	a.publishDriveRemoval(user, wasShared)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) publishDriveRemoval(user authUser, wasShared bool) {
	if wasShared {
		a.events.publishDrive("")
	} else {
		a.events.publishDrive(user.Username)
	}
}

func (a *App) listDriveTrash(w http.ResponseWriter, user authUser) {
	a.purgeExpiredDriveTrash()
	a.mu.RLock()
	defer a.mu.RUnlock()
	rows, err := a.db.Query(`SELECT `+driveColumns+` FROM drive_nodes WHERE owner = ? AND trashed_at != '' ORDER BY trashed_at DESC`, user.Username)
	if err != nil {
		writeDriveError(w, err)
		return
	}
	items := []DriveNode{}
	for rows.Next() {
		n, err := scanDriveNode(rows)
		if err != nil {
			rows.Close()
			writeDriveError(w, err)
			return
		}
		items = append(items, n)
	}
	rows.Close()
	for i := range items {
		if items[i].ParentID != "" {
			if chain, err := a.driveChainLocked(items[i].ParentID); err == nil {
				items[i].Location = chainLocation(chain)
			}
		}
	}
	if err := a.fillDriveFolderStatsLocked(items); err != nil {
		writeDriveError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, driveListing{Path: []DriveNode{}, Items: items})
}

// restoreDriveNode puts a trashed node back into its folder, or into the root when that
// folder is gone or itself in the bin; a clashing name gets a " (2)" suffix.
func (a *App) restoreDriveNode(w http.ResponseWriter, r *http.Request, user authUser) {
	var body struct {
		ID string `json:"id"`
	}
	if !decodeDriveBody(w, r, &body) {
		return
	}
	a.mu.Lock()
	node, err := a.restoreDriveNodeLocked(body.ID, user)
	a.mu.Unlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	a.fillDriveURLs(&node)
	if node.sharedEffective() {
		a.events.publishDrive("")
	} else {
		a.events.publishDrive(user.Username)
	}
	writeJSON(w, http.StatusOK, node)
}

// restoreDriveNodeLocked does restoreDriveNode's work and returns the restored node with its Location.
func (a *App) restoreDriveNodeLocked(id string, user authUser) (DriveNode, error) {
	node, _, err := a.ownedDriveNodeLocked(id, user)
	if err != nil {
		return DriveNode{}, err
	}
	if node.TrashedAt == "" {
		return node, newBadItemRequest("不在回收站中")
	}
	if _, err := a.ownedDriveFolderLocked(node.ParentID, user); err != nil {
		node.ParentID = ""
	}
	if node.Name, err = a.freeDriveNameLocked(node.Owner, node.ParentID, node.Name); err != nil {
		return node, err
	}
	if _, err := a.db.Exec(`UPDATE drive_nodes SET trashed_at = '', parent_id = ?, name = ? WHERE id = ?`, node.ParentID, node.Name, node.ID); err != nil {
		return node, err
	}
	chain, err := a.driveChainLocked(node.ID)
	if err != nil {
		return node, err
	}
	restored := chain[len(chain)-1]
	restored.Location = chainLocation(chain[:len(chain)-1])
	return restored, nil
}

func (a *App) emptyDriveTrash(w http.ResponseWriter, user authUser) {
	a.mu.Lock()
	stored, err := func() ([]string, error) {
		ids, err := a.queryIDsLocked(`SELECT id FROM drive_nodes WHERE owner = ? AND trashed_at != ''`, user.Username)
		if err != nil {
			return nil, err
		}
		return a.purgeDriveSubtreesLocked(ids)
	}()
	a.mu.Unlock()
	if err != nil {
		writeDriveError(w, err)
		return
	}
	a.removeDriveFiles(stored)
	a.events.publishDrive(user.Username)
	w.WriteHeader(http.StatusNoContent)
}

// purgeExpiredDriveTrash permanently deletes what has been in the bin longer than driveTrashRetention.
func (a *App) purgeExpiredDriveTrash() {
	cutoff := time.Now().UTC().Add(-driveTrashRetention).Format(time.RFC3339Nano)
	a.mu.Lock()
	stored, err := func() ([]string, error) {
		ids, err := a.queryIDsLocked(`SELECT id FROM drive_nodes WHERE trashed_at != '' AND trashed_at < ?`, cutoff)
		if err != nil || len(ids) == 0 {
			return nil, err
		}
		return a.purgeDriveSubtreesLocked(ids)
	}()
	a.mu.Unlock()
	if err != nil {
		log.Printf("drive: purge expired trash: %v", err)
		return
	}
	a.removeDriveFiles(stored)
}

func (a *App) queryIDsLocked(query string, args ...any) ([]string, error) {
	rows, err := a.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// purgeDriveSubtreesLocked deletes the given nodes and everything below them, returning
// the stored file names to remove from disk once the lock is released.
func (a *App) purgeDriveSubtreesLocked(rootIDs []string) ([]string, error) {
	var ids, stored []string
	seen := map[string]bool{}
	for _, root := range rootIDs {
		rows, err := a.db.Query(`WITH RECURSIVE subtree(id) AS (
				SELECT id FROM drive_nodes WHERE id = ?
				UNION ALL SELECT d.id FROM drive_nodes d JOIN subtree s ON d.parent_id = s.id
			) SELECT d.id, d.stored_name FROM drive_nodes d JOIN subtree s ON d.id = s.id`, root)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, storedName string
			if err := rows.Scan(&id, &storedName); err != nil {
				rows.Close()
				return nil, err
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
			if storedName != "" {
				stored = append(stored, storedName)
			}
		}
		rows.Close()
	}
	tx, err := a.db.Begin()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(`DELETE FROM drive_nodes WHERE id = ?`, id); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM drive_links WHERE node_id = ?`, id); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	return stored, tx.Commit()
}

func (a *App) removeDriveFiles(stored []string) {
	for _, name := range stored {
		if err := os.Remove(filepath.Join(a.driveDir(), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("drive: remove %s: %v", name, err)
		}
		_ = os.Remove(a.drivePreviewPath(name))
	}
}
