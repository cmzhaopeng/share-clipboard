package app

import (
	"strings"
)

// Folder statistics: every folder in a listing carries how many files it holds and how
// many bytes those files take on the server, counting everything below it (subfolders
// included). Items in the recycle bin are left out, except that a trashed folder shown in
// the bin still counts what it holds, since that is what a restore brings back.
//
// The numbers are worked out on each listing with one recursive query over the
// drive_nodes(parent_id) index, so there is no cached total to drift out of step with
// uploads, moves, trash and restore. A listing only walks the folders it shows.

// driveStatsBatch keeps the IN (...) list well under SQLite's variable limit.
const driveStatsBatch = 500

type driveFolderStats struct {
	files int64
	bytes int64
}

// fillDriveFolderStatsLocked sets FileCount and TotalSize on each folder in nodes.
func (a *App) fillDriveFolderStatsLocked(nodes []DriveNode) error {
	var ids []string
	for _, n := range nodes {
		if n.Kind == driveFolder {
			ids = append(ids, n.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	stats := make(map[string]driveFolderStats, len(ids))
	for start := 0; start < len(ids); start += driveStatsBatch {
		end := min(start+driveStatsBatch, len(ids))
		if err := a.driveFolderStatsLocked(ids[start:end], stats); err != nil {
			return err
		}
	}
	for i := range nodes {
		if nodes[i].Kind != driveFolder {
			continue
		}
		s := stats[nodes[i].ID]
		files, bytes := s.files, s.bytes
		nodes[i].FileCount, nodes[i].TotalSize = &files, &bytes
	}
	return nil
}

func (a *App) driveFolderStatsLocked(ids []string, into map[string]driveFolderStats) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	// root is the listed folder each row was reached from; the walk descends only into
	// live (not trashed) children of folders.
	rows, err := a.db.Query(`WITH RECURSIVE tree(root, id, kind, size) AS (
			SELECT id, id, kind, 0 FROM drive_nodes WHERE id IN (`+placeholders+`)
			UNION ALL
			SELECT t.root, d.id, d.kind, d.size
			FROM drive_nodes d JOIN tree t ON d.parent_id = t.id
			WHERE d.trashed_at = '' AND t.kind = 'folder'
		) SELECT root,
			COALESCE(SUM(CASE WHEN kind = 'file' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN kind = 'file' THEN size ELSE 0 END), 0)
		FROM tree GROUP BY root`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var s driveFolderStats
		if err := rows.Scan(&id, &s.files, &s.bytes); err != nil {
			return err
		}
		into[id] = s
	}
	return rows.Err()
}
