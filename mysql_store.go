package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// DocumentRecord represents metadata stored in the MySQL documents table.
type DocumentRecord struct {
	ID       uint64
	Filename string
	Filepath string
	FileType string
	Category string
	Topic    string
	FileHash string
}

// StoredChunk pairs a newly inserted MySQL chunk ID with its text and metadata.
type StoredChunk struct {
	ID            uint64
	DocumentID    uint64
	ChunkIndex    int
	PageOrSection string
	Content       string
}

// RetrievedChunk represents a full chunk record joined with its source document metadata.
type RetrievedChunk struct {
	ChunkID       uint64
	DocumentID    uint64
	Filename      string
	Category      string
	Topic         string
	PageOrSection string
	Content       string
	Score         float64
}

type mysqlStore struct {
	db *sql.DB
}

func envOrDefault(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

func newMySQLStore(ctx context.Context) (*mysqlStore, error) {
	host := envOrDefault("MYSQL_HOST", "localhost")
	port := envOrDefault("MYSQL_PORT", "3306")
	dbName := envOrDefault("MYSQL_DATABASE", "chatbot_rag")
	user := envOrDefault("MYSQL_USER", "chatbot")
	pass := envOrDefault("MYSQL_PASSWORD", "chatbotpass")

	dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true&charset=utf8mb4&collation=utf8mb4_unicode_ci",
		user, pass, host, port, dbName)

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		db.Close()
		return nil, err
	}

	store := &mysqlStore{db: db}
	if err := store.ensureSchema(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

func (s *mysqlStore) close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *mysqlStore) ensureSchema(ctx context.Context) error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS documents (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
			filename VARCHAR(255) NOT NULL,
			filepath VARCHAR(500) NOT NULL,
			file_type VARCHAR(20) NOT NULL,
			category VARCHAR(50) NOT NULL,
			topic VARCHAR(100) NOT NULL DEFAULT 'umum',
			file_hash VARCHAR(64) NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (id),
			UNIQUE KEY uq_documents_filepath (filepath),
			KEY idx_documents_category_topic (category, topic)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,
		`CREATE TABLE IF NOT EXISTS chunks (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
			document_id BIGINT UNSIGNED NOT NULL,
			chunk_index INT NOT NULL,
			page_or_section VARCHAR(100) NOT NULL DEFAULT '',
			content LONGTEXT NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (id),
			KEY idx_chunks_document_id (document_id),
			CONSTRAINT fk_chunks_document
				FOREIGN KEY (document_id) REFERENCES documents (id)
				ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,
	}

	for _, q := range queries {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("gagal memastikan skema MySQL: %w", err)
		}
	}
	return nil
}

func (s *mysqlStore) countChunks(ctx context.Context) (int, error) {
	var total int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM chunks").Scan(&total)
	return total, err
}

func (s *mysqlStore) getDocumentByPath(ctx context.Context, relPath string) (uint64, string, bool, error) {
	var id uint64
	var hash string
	err := s.db.QueryRowContext(ctx,
		"SELECT id, file_hash FROM documents WHERE filepath = ?",
		relPath,
	).Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return id, hash, true, nil
}

func (s *mysqlStore) saveDocumentChunks(ctx context.Context, doc DocumentRecord, chunks []TextChunk) ([]StoredChunk, []uint64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	var docID uint64
	var oldChunkIDs []uint64

	err = tx.QueryRowContext(ctx,
		"SELECT id FROM documents WHERE filepath = ? FOR UPDATE",
		doc.Filepath,
	).Scan(&docID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, insErr := tx.ExecContext(ctx,
			`INSERT INTO documents (filename, filepath, file_type, category, topic, file_hash)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			doc.Filename, doc.Filepath, doc.FileType, doc.Category, doc.Topic, doc.FileHash,
		)
		if insErr != nil {
			return nil, nil, insErr
		}
		lastID, idErr := res.LastInsertId()
		if idErr != nil {
			return nil, nil, idErr
		}
		docID = uint64(lastID)
	case err != nil:
		return nil, nil, err
	default:
		rows, qErr := tx.QueryContext(ctx, "SELECT id FROM chunks WHERE document_id = ?", docID)
		if qErr != nil {
			return nil, nil, qErr
		}
		for rows.Next() {
			var cid uint64
			if scanErr := rows.Scan(&cid); scanErr != nil {
				rows.Close()
				return nil, nil, scanErr
			}
			oldChunkIDs = append(oldChunkIDs, cid)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			return nil, nil, rowsErr
		}
		rows.Close()

		if _, delErr := tx.ExecContext(ctx, "DELETE FROM chunks WHERE document_id = ?", docID); delErr != nil {
			return nil, nil, delErr
		}
		if _, updErr := tx.ExecContext(ctx,
			`UPDATE documents
			 SET filename = ?, file_type = ?, category = ?, topic = ?, file_hash = ?
			 WHERE id = ?`,
			doc.Filename, doc.FileType, doc.Category, doc.Topic, doc.FileHash, docID,
		); updErr != nil {
			return nil, nil, updErr
		}
	}

	stmt, err := tx.PrepareContext(ctx,
		"INSERT INTO chunks (document_id, chunk_index, page_or_section, content) VALUES (?, ?, ?, ?)",
	)
	if err != nil {
		return nil, nil, err
	}
	defer stmt.Close()

	stored := make([]StoredChunk, 0, len(chunks))
	for _, ch := range chunks {
		res, execErr := stmt.ExecContext(ctx, docID, ch.ChunkIndex, ch.PageOrSection, ch.Content)
		if execErr != nil {
			return nil, nil, execErr
		}
		chunkID, idErr := res.LastInsertId()
		if idErr != nil {
			return nil, nil, idErr
		}
		stored = append(stored, StoredChunk{
			ID:            uint64(chunkID),
			DocumentID:    docID,
			ChunkIndex:    ch.ChunkIndex,
			PageOrSection: ch.PageOrSection,
			Content:       ch.Content,
		})
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return stored, oldChunkIDs, nil
}

func (s *mysqlStore) fetchChunksByIDs(ctx context.Context, ids []uint64) ([]RetrievedChunk, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}

	query := fmt.Sprintf(
		`SELECT c.id, d.id, d.filename, d.category, d.topic, c.page_or_section, c.content
		 FROM chunks c
		 INNER JOIN documents d ON d.id = c.document_id
		 WHERE c.id IN (%s)`,
		strings.Join(placeholders, ","),
	)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := make(map[uint64]RetrievedChunk, len(ids))
	for rows.Next() {
		var item RetrievedChunk
		if err := rows.Scan(
			&item.ChunkID,
			&item.DocumentID,
			&item.Filename,
			&item.Category,
			&item.Topic,
			&item.PageOrSection,
			&item.Content,
		); err != nil {
			return nil, err
		}
		byID[item.ChunkID] = item
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	ordered := make([]RetrievedChunk, 0, len(byID))
	for _, id := range ids {
		if item, ok := byID[id]; ok {
			ordered = append(ordered, item)
		}
	}
	return ordered, nil
}
