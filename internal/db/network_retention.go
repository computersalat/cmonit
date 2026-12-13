package db

import (
	"database/sql"
	"fmt"
	"time"
)

// Fixed-width UTC text makes the retention and latest-sample indexes sort by time.
const networkCollectedAtFormat = "2006-01-02 15:04:05.000000000"

const networkRetentionBatchSize = 1000

func migrateNetworkMetricsRetention(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	type sample struct {
		id int64
		at string
	}
	var lastID int64
	batch := make([]sample, 0, networkRetentionBatchSize)
	update, err := tx.Prepare(`UPDATE network_metrics SET collected_at = ? WHERE id = ?`)
	if err != nil {
		return err
	}
	defer update.Close()

	for {
		batch = batch[:0]
		// Read the original text so the driver cannot interpret legacy timestamps first.
		rows, err := tx.Query(`SELECT id, CAST(collected_at AS TEXT) FROM network_metrics
			WHERE id > ? ORDER BY id LIMIT ?`, lastID, networkRetentionBatchSize)
		if err != nil {
			return err
		}
		for rows.Next() {
			var s sample
			if err := rows.Scan(&s.id, &s.at); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, s)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, s := range batch {
			lastID = s.id
			at, ok := parseStoredTime(s.at)
			if !ok {
				return fmt.Errorf("unrecognized network_metrics.collected_at for row %d", s.id)
			}
			normalized := at.UTC().Format(networkCollectedAtFormat)
			if normalized != s.at {
				if _, err := update.Exec(normalized, s.id); err != nil {
					return err
				}
			}
		}
	}
	if _, err := tx.Exec(createNetworkMetricsRetentionIndex); err != nil {
		return err
	}
	if err := setSchemaVersion(tx, 21); err != nil {
		return err
	}
	return tx.Commit()
}

func pruneNetworkMetrics(db *sql.DB, cutoff time.Time) (int64, error) {
	before := cutoff.UTC().Format(networkCollectedAtFormat)
	var deleted int64
	for {
		// Each batch commits separately so collector requests can use the single connection.
		res, err := db.Exec(`DELETE FROM network_metrics WHERE id IN (
			SELECT id FROM network_metrics WHERE collected_at < ?
			ORDER BY collected_at LIMIT ?
		)`, before, networkRetentionBatchSize)
		if err != nil {
			return deleted, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deleted, err
		}
		deleted += n
		if n < networkRetentionBatchSize {
			return deleted, nil
		}
	}
}
