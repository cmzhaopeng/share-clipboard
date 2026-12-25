package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Batch operations on several drive nodes at once, as picked in the web UI's 多选 mode:
//
//	POST /api/drive/batch {"action":"trash"|"move"|"copy"|"restore"|"purge","ids":[...],"targetId":""}
//
// trash and move work on the user's own nodes, exactly like DELETE and PATCH {"parentId"}
// on each one; restore and purge work on the user's own nodes in the recycle bin like
// POST /api/drive/restore and DELETE ?permanent=1. copy duplicates nodes the user can see (their own, or shared ones) into a
// folder of their own, folders with everything in them; the copies are private, get a
// " (2)" suffix when the name is taken and carry no public links. Stored files are
// hard-linked, so a copy takes no extra disk space until one side is deleted.
//
// Each node succeeds or fails on its own; the answer lists the failures:
//
//	{"done": 3, "failed": [{"id","name","error"}]}

const (
	maxDriveBatchIDs = 1000
	// maxDriveCopyNodes bounds how many nodes (files and folders) one copy request creates.
	maxDriveCopyNodes = 10000
)

type driveBatchFailure struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Error string `json:"error"`
}

type driveBatchResult struct {
	Done   int                 `json:"done"`
	Failed []driveBatchFailure `json:"failed"`
}

func driveErrorText(err error) string {
	switch {
	case errors.Is(err, errDriveNotFound):
		return "文件或文件夹不存在"
	case errors.Is(err, errDriveConflict), errors.Is(err, errBadItemRequest):
		return err.Error()
	default:
		log.Printf("drive batch: %v", err)
		return "操作失败"
	}
}

func (a *App) batchDrive(w http.ResponseWriter, r *http.Request, user authUser) {
	var body struct {
		Action   string   `json:"action"`
		IDs      []string `json:"ids"`
		TargetID string   `json:"targetId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if len(body.IDs) == 0 || len(body.IDs) > maxDriveBatchIDs {
		writeDriveError(w, newBadItemRequest(fmt.Sprintf("一次可处理 1 到 %d 项", maxDriveBatchIDs)))
		return
	}
	target := strings.TrimSpace(body.TargetID)
	// Stored files of purged nodes, removed from disk once the lock is released.
	var purged []string
	var op func(id string) (string, error)
	switch body.Action {
	case "trash":
		op = func(id string) (string, error) { return a.trashDriveNodeLocked(id, user) }
	case "move":
		op = func(id string) (string, error) { return a.moveDriveNodeLocked(id, target, user) }
	case "copy":
		budget := maxDriveCopyNodes
		op = func(id string) (string, error) { return a.copyDriveNodeLocked(r, id, target, user, &budget) }
	case "restore":
		op = func(id string) (string, error) {
			node, err := a.restoreDriveNodeLocked(id, user)
			return node.Name, err
		}
	case "purge":
		op = func(id string) (string, error) {
			node, _, err := a.ownedDriveNodeLocked(id, user)
			if err != nil {
				return "", err
			}
			stored, err := a.purgeDriveSubtreesLocked([]string{node.ID})
			if err != nil {
				return node.Name, err
			}
			purged = append(purged, stored...)
			return node.Name, nil
		}
	default:
		writeDriveError(w, newBadItemRequest("未知操作"))
		return
	}

	result := driveBatchResult{Failed: []driveBatchFailure{}}
	seen := map[string]bool{}
	a.mu.Lock()
	for _, id := range body.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		name, err := op(id)
		if err != nil {
			result.Failed = append(result.Failed, driveBatchFailure{ID: id, Name: name, Error: driveErrorText(err)})
			continue
		}
		result.Done++
	}
	a.mu.Unlock()
	a.removeDriveFiles(purged)
	if result.Done > 0 {
		// Trash and move can change what others see in shared folders; copies land in the
		// user's own folder, which may itself be shared.
		a.events.publishDrive("")
	}
	writeJSON(w, http.StatusOK, result)
}

// trashDriveNodeLocked moves one of the user's nodes to the recycle bin and returns its name.
func (a *App) trashDriveNodeLocked(id string, user authUser) (string, error) {
	node, chain, err := a.ownedDriveNodeLocked(id, user)
	if err != nil {
		return "", err
	}
	if chainTrashed(chain) {
		return node.Name, errDriveNotFound
	}
	_, err = a.db.Exec(`UPDATE drive_nodes SET trashed_at = ? WHERE id = ?`, time.Now().UTC().Format(time.RFC3339Nano), node.ID)
	return node.Name, err
}

// moveDriveNodeLocked puts one of the user's nodes into target and returns its name.
func (a *App) moveDriveNodeLocked(id, target string, user authUser) (string, error) {
	node, chain, err := a.ownedDriveNodeLocked(id, user)
	if err != nil {
		return "", err
	}
	if chainTrashed(chain) {
		return node.Name, errDriveNotFound
	}
	if node.ParentID == target {
		return node.Name, nil
	}
	if err := a.checkDriveTargetLocked(node.ID, target, user, "不能移动到自身或其子文件夹中"); err != nil {
		return node.Name, err
	}
	if taken, err := a.driveNameTakenLocked(node.Owner, target, node.Name, node.ID); err != nil || taken {
		if err == nil {
			err = errDriveConflict
		}
		return node.Name, err
	}
	_, err = a.db.Exec(`UPDATE drive_nodes SET parent_id = ?, updated_at = ? WHERE id = ?`, target, time.Now().UTC().Format(time.RFC3339Nano), node.ID)
	return node.Name, err
}

// copyDriveNodeLocked copies a node the user can see, and everything below it, into
// target. budget is how many more nodes this request may still create.
func (a *App) copyDriveNodeLocked(r *http.Request, id, target string, user authUser, budget *int) (string, error) {
	source, _, err := a.visibleDriveNodeLocked(id, user)
	if err != nil {
		return "", err
	}
	if err := a.checkDriveTargetLocked(source.ID, target, user, "不能复制到自身或其子文件夹中"); err != nil {
		return source.Name, err
	}
	nodes, err := a.driveSubtreeLocked(source.ID, *budget)
	if err != nil {
		return source.Name, err
	}
	rootName, err := a.freeDriveNameLocked(user.Username, target, source.Name)
	if err != nil {
		return source.Name, err
	}

	now := time.Now().UTC()
	newIDs := make(map[string]string, len(nodes))
	for _, n := range nodes {
		newIDs[n.ID] = randomID()
	}
	var created []string
	cleanup := func() {
		for _, path := range created {
			_ = os.Remove(path)
		}
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		return source.Name, err
	}
	for _, n := range nodes {
		c := DriveNode{
			ID: newIDs[n.ID], Owner: user.Username, ParentID: newIDs[n.ParentID], Kind: n.Kind, Name: n.Name,
			Size: n.Size, MimeType: n.MimeType, Visibility: visibilityPrivate, CreatedAt: now, UpdatedAt: now,
			ContentHash: n.ContentHash,
		}
		if n.ID == source.ID {
			c.ParentID, c.Name = target, rootName
		}
		if n.Kind == driveFile && n.StoredName != "" {
			c.StoredName = c.ID + filepath.Ext(n.StoredName)
			src, dst := filepath.Join(a.driveDir(), n.StoredName), filepath.Join(a.driveDir(), c.StoredName)
			if err := os.Link(src, dst); err != nil {
				if err := copyFile(src, dst); err != nil {
					_ = tx.Rollback()
					cleanup()
					return source.Name, err
				}
			}
			created = append(created, dst)
			if preview := a.drivePreviewPath(c.StoredName); os.Link(a.drivePreviewPath(n.StoredName), preview) == nil {
				created = append(created, preview)
			}
		}
		if err := a.insertDriveNodeLocked(r.Context(), tx, c); err != nil {
			_ = tx.Rollback()
			cleanup()
			return source.Name, err
		}
	}
	if err := tx.Commit(); err != nil {
		cleanup()
		return source.Name, err
	}
	*budget -= len(nodes)
	return source.Name, nil
}

// driveSubtreeLocked returns rootID and the live (not trashed) nodes below it, failing
// when there are more than limit.
func (a *App) driveSubtreeLocked(rootID string, limit int) ([]DriveNode, error) {
	rows, err := a.db.Query(`WITH RECURSIVE subtree(id, depth) AS (
			SELECT id, 0 FROM drive_nodes WHERE id = ?
			UNION ALL SELECT d.id, s.depth + 1 FROM drive_nodes d JOIN subtree s ON d.parent_id = s.id
			WHERE d.trashed_at = '' AND s.depth < ?
		) SELECT `+driveColumns+` FROM drive_nodes WHERE id IN (SELECT id FROM subtree) LIMIT ?`, rootID, maxDriveDepth, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []DriveNode
	for rows.Next() {
		n, err := scanDriveNode(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(nodes) > limit {
		return nil, newBadItemRequest(fmt.Sprintf("一次最多复制 %d 个文件和文件夹", maxDriveCopyNodes))
	}
	return nodes, nil
}
