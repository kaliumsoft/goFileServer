package slm

import (
	"context"
	"database/sql"
	"fmt"

	"ncclone/internal/db"
)

type ReverseItem struct {
	GenerationID int64
	SourceID     int64
	SourcePath   string
	ReplicaID    int64
	ObjectKey    string
}

// BuildReversePlan inventories verified replicas for every generation currently sourced elsewhere.
// It performs no writes and refuses a plan with an uncovered generation.
func BuildReversePlan(ctx context.Context, d *db.DB, destinationID int64) ([]ReverseItem, error) {
	rows, err := d.Query(ctx, `SELECT g.id, g.source_storage_id, g.source_path,
		c.storage_id, c.object_key
		FROM slm_generations g LEFT JOIN slm_copies c
		ON c.generation_id = g.id AND c.state = 'verified'
		WHERE COALESCE(g.source_storage_id, 0) <> ? ORDER BY g.id`, destinationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReverseItem
	for rows.Next() {
		var item ReverseItem
		var replicaID sql.NullInt64
		var objectKey sql.NullString
		if err := rows.Scan(&item.GenerationID, &item.SourceID, &item.SourcePath, &replicaID, &objectKey); err != nil {
			return nil, err
		}
		if !replicaID.Valid || !objectKey.Valid {
			return nil, fmt.Errorf("generation %d has no verified reverse copy", item.GenerationID)
		}
		item.ReplicaID = replicaID.Int64
		item.ObjectKey = objectKey.String
		out = append(out, item)
	}
	return out, rows.Err()
}
