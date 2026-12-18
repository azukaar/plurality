package search

import (
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/azukaar/plurality/src/utils"
)

// search_meta keys.
const (
	metaModel     = "embedding_model"
	metaDimension = "embedding_dimension"
	// metaRebuildUntil holds the highest message ID still owed a re-embed.
	// Newer messages are embedded as they are saved. Absent = nothing to do.
	metaRebuildUntil = "rebuild_until"
)

// PrepareIndex makes sure vec_embeddings exists and matches the configured
// model. Vectors from different models can't be compared (and vec0 tables have
// a fixed width), so on a change the table is emptied and a rebuild is queued.
func PrepareIndex(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS search_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		return err
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var tables int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'vec_embeddings'`).Scan(&tables); err != nil {
		return err
	}
	exists := tables > 0

	model, dimension := legacyEmbeddingModel, strconv.Itoa(legacyEmbeddingDimension)
	if err := readMeta(tx, metaModel, &model); err != nil {
		return err
	}
	if err := readMeta(tx, metaDimension, &dimension); err != nil {
		return err
	}

	wantDimension := strconv.Itoa(embeddingDimension)
	if !exists || model != embeddingModel || dimension != wantDimension {
		if exists {
			utils.Log("[Search] embedding model changed (%s/%s -> %s/%s), rebuilding the search index", model, dimension, embeddingModel, wantDimension)
			if _, err := tx.Exec(`DROP TABLE vec_embeddings`); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`CREATE VIRTUAL TABLE vec_embeddings USING vec0(
	source_type TEXT NOT NULL,
	source_id   TEXT NOT NULL,
	embedding   float[%d] distance_metric=cosine
)`, embeddingDimension)); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO search_meta(key, value) SELECT ?, MAX(id) FROM messages HAVING MAX(id) IS NOT NULL`, metaRebuildUntil); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(`INSERT OR REPLACE INTO search_meta(key, value) VALUES (?, ?), (?, ?)`,
		metaModel, embeddingModel, metaDimension, wantDimension); err != nil {
		return err
	}
	return tx.Commit()
}

// readMeta leaves dst untouched when the key is missing.
func readMeta(tx *sql.Tx, key string, dst *string) error {
	err := tx.QueryRow(`SELECT value FROM search_meta WHERE key = ?`, key).Scan(dst)
	if err == sql.ErrNoRows {
		return nil
	}
	return err
}

// Waits between attempts at one message, and how many messages in a row may
// fail before the rebuild gives up until the next server start.
var rebuildRetryDelays = []time.Duration{5 * time.Second, 30 * time.Second}

const rebuildMaxFailures = 5

// RebuildIndex embeds the messages a model change left without a vector,
// newest first. It resumes where it stopped if the server restarts midway.
// textOf extracts the searchable text from a message's stored content.
func RebuildIndex(db *sql.DB, liteLLMBaseURL string, textOf func(content string) string) {
	if liteLLMBaseURL == "" {
		return
	}

	ids, err := pendingMessages(db)
	if err != nil {
		utils.Error("[Search] listing messages to re-embed failed", err)
		return
	}
	if len(ids) > 0 {
		utils.Log("[Search] re-embedding %d messages", len(ids))
	}

	failures, skipped := 0, 0
	for _, id := range ids {
		var content sql.NullString
		err := db.QueryRow(`SELECT content FROM messages WHERE id = ?`, id).Scan(&content)
		if err == sql.ErrNoRows {
			continue // deleted meanwhile
		}
		if err != nil {
			utils.Error("[Search] rebuild stopped", err)
			return
		}

		text := textOf(content.String)
		err = embedAndStore(db, liteLLMBaseURL, "message", id, text)
		for _, delay := range rebuildRetryDelays {
			if err == nil {
				break
			}
			time.Sleep(delay)
			err = embedAndStore(db, liteLLMBaseURL, "message", id, text)
		}
		if err == nil {
			failures = 0
			continue
		}

		failures++
		skipped++
		utils.Warn("[Search] could not re-embed message %s: %v", id, err)
		if failures >= rebuildMaxFailures {
			utils.Warn("[Search] rebuild paused after %d failures in a row, it resumes at the next start", failures)
			return
		}
	}

	if _, err := db.Exec(`DELETE FROM search_meta WHERE key = ?`, metaRebuildUntil); err != nil {
		utils.Error("[Search] finishing the rebuild failed", err)
		return
	}
	if len(ids) > 0 {
		utils.Log("[Search] search index rebuilt (%d messages, %d skipped)", len(ids), skipped)
	}
}

func pendingMessages(db *sql.DB) ([]string, error) {
	// The IDs are read up front: user databases have a single connection, so
	// nothing else could run while rows are open.
	rows, err := db.Query(`SELECT CAST(id AS TEXT) FROM messages
WHERE role IN ('user', 'assistant')
  AND id <= (SELECT CAST(value AS INTEGER) FROM search_meta WHERE key = ?)
  AND CAST(id AS TEXT) NOT IN (SELECT source_id FROM vec_embeddings WHERE source_type = 'message')
ORDER BY messages.id DESC`, metaRebuildUntil)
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
