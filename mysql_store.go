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

// UserRecord represents an application account (user or admin).
type UserRecord struct {
	ID           uint64    `json:"id"`
	Username     string    `json:"username"`
	FullName     string    `json:"full_name"`
	PasswordHash string    `json:"-"`
	Role         string    `json:"role"`
	IsActive     bool      `json:"is_active"`
	CreatedAt    time.Time `json:"created_at"`
}

// AdminStats holds high-level system counters for the admin dashboard.
type AdminStats struct {
	TotalUsers     int `json:"total_users"`
	TotalDocuments int `json:"total_documents"`
	TotalChunks    int `json:"total_chunks"`
	TotalChats     int `json:"total_chats"`
}

// AdminDocumentSummary summarizes each indexed document for the admin dashboard.
type AdminDocumentSummary struct {
	ID         uint64    `json:"id"`
	Filename   string    `json:"filename"`
	Category   string    `json:"category"`
	Topic      string    `json:"topic"`
	FileType   string    `json:"file_type"`
	ChunkCount int       `json:"chunk_count"`
	CreatedAt  time.Time `json:"created_at"`
}

// ChatLogEntry records a user query and RAG answer for auditing / admin review.
type ChatLogEntry struct {
	ID        uint64    `json:"id"`
	Username  string    `json:"username"`
	FullName  string    `json:"full_name"`
	Topic     string    `json:"topic"`
	Question  string    `json:"question"`
	Answer    string    `json:"answer"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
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
		`CREATE TABLE IF NOT EXISTS users (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
			username VARCHAR(100) NOT NULL,
			full_name VARCHAR(150) NOT NULL DEFAULT '',
			password_hash VARCHAR(255) NOT NULL,
			role ENUM('user', 'admin') NOT NULL DEFAULT 'user',
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (id),
			UNIQUE KEY uq_users_username (username)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,
		`CREATE TABLE IF NOT EXISTS sessions (
			token_hash VARCHAR(64) NOT NULL,
			user_id BIGINT UNSIGNED NOT NULL,
			expires_at TIMESTAMP NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (token_hash),
			KEY idx_sessions_user_id (user_id),
			CONSTRAINT fk_sessions_user
				FOREIGN KEY (user_id) REFERENCES users (id)
				ON DELETE CASCADE
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;`,
		`CREATE TABLE IF NOT EXISTS chat_logs (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
			user_id BIGINT UNSIGNED NOT NULL,
			topic VARCHAR(100) NOT NULL DEFAULT '',
			question TEXT NOT NULL,
			answer LONGTEXT NOT NULL,
			source VARCHAR(500) NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (id),
			KEY idx_chat_logs_user_id (user_id),
			KEY idx_chat_logs_created_at (created_at),
			CONSTRAINT fk_chat_logs_user
				FOREIGN KEY (user_id) REFERENCES users (id)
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

func (s *mysqlStore) countUsers(ctx context.Context) (int, error) {
	var total int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&total)
	return total, err
}

func (s *mysqlStore) ensureDefaultAccounts(ctx context.Context) error {
	total, err := s.countUsers(ctx)
	if err != nil {
		return err
	}
	if total > 0 {
		return nil
	}

	adminUser := envOrDefault("ADMIN_USERNAME", "admin")
	adminPass := envOrDefault("ADMIN_PASSWORD", "admin123")
	adminHash, err := hashPassword(adminPass)
	if err != nil {
		return err
	}
	if _, err := s.createUser(ctx, adminUser, "Administrator", adminHash, "admin"); err != nil {
		return err
	}

	if !strings.EqualFold(envOrDefault("SEED_DEMO_USER", "true"), "false") {
		userPass := envOrDefault("DEMO_USER_PASSWORD", "user123")
		userHash, err := hashPassword(userPass)
		if err != nil {
			return err
		}
		if _, err := s.createUser(ctx, "user", "Pengguna Demo", userHash, "user"); err != nil {
			return err
		}
	}
	return nil
}

func (s *mysqlStore) getUserByUsername(ctx context.Context, username string) (*UserRecord, error) {
	var u UserRecord
	err := s.db.QueryRowContext(ctx,
		`SELECT id, username, full_name, password_hash, role, is_active, created_at
		 FROM users WHERE username = ?`,
		username,
	).Scan(&u.ID, &u.Username, &u.FullName, &u.PasswordHash, &u.Role, &u.IsActive, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *mysqlStore) getUserByID(ctx context.Context, id uint64) (*UserRecord, error) {
	var u UserRecord
	err := s.db.QueryRowContext(ctx,
		`SELECT id, username, full_name, password_hash, role, is_active, created_at
		 FROM users WHERE id = ?`,
		id,
	).Scan(&u.ID, &u.Username, &u.FullName, &u.PasswordHash, &u.Role, &u.IsActive, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *mysqlStore) createUser(ctx context.Context, username, fullName, passwordHash, role string) (*UserRecord, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users (username, full_name, password_hash, role, is_active)
		 VALUES (?, ?, ?, ?, TRUE)`,
		username, fullName, passwordHash, role,
	)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.getUserByID(ctx, uint64(id))
}

func (s *mysqlStore) updateUserPassword(ctx context.Context, userID uint64, passwordHash string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE users SET password_hash = ? WHERE id = ?", passwordHash, userID)
	return err
}

func (s *mysqlStore) updateUserAdminFields(ctx context.Context, userID uint64, fullName, role string, isActive bool) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE users SET full_name = ?, role = ?, is_active = ? WHERE id = ?",
		fullName, role, isActive, userID,
	)
	return err
}

func (s *mysqlStore) deleteUser(ctx context.Context, userID uint64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM users WHERE id = ?", userID)
	return err
}

func (s *mysqlStore) listUsers(ctx context.Context) ([]UserRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, username, full_name, role, is_active, created_at
		 FROM users
		 ORDER BY role = 'admin' DESC, id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []UserRecord
	for rows.Next() {
		var u UserRecord
		if err := rows.Scan(&u.ID, &u.Username, &u.FullName, &u.Role, &u.IsActive, &u.CreatedAt); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

func (s *mysqlStore) createSession(ctx context.Context, tokenHash string, userID uint64, expiresAt time.Time) error {
	_, _ = s.db.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at <= NOW()")
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)",
		tokenHash, userID, expiresAt,
	)
	return err
}

func (s *mysqlStore) getSessionUser(ctx context.Context, tokenHash string) (*UserRecord, error) {
	var u UserRecord
	err := s.db.QueryRowContext(ctx,
		`SELECT u.id, u.username, u.full_name, u.password_hash, u.role, u.is_active, u.created_at
		 FROM sessions s
		 INNER JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = ? AND s.expires_at > NOW() AND u.is_active = TRUE`,
		tokenHash,
	).Scan(&u.ID, &u.Username, &u.FullName, &u.PasswordHash, &u.Role, &u.IsActive, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *mysqlStore) deleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE token_hash = ?", tokenHash)
	return err
}

func (s *mysqlStore) saveChatLog(ctx context.Context, userID uint64, topic, question, answer, source string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO chat_logs (user_id, topic, question, answer, source)
		 VALUES (?, ?, ?, ?, ?)`,
		userID, topic, question, answer, source,
	)
	return err
}

func (s *mysqlStore) getAdminStats(ctx context.Context) (AdminStats, error) {
	var stats AdminStats
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&stats.TotalUsers); err != nil {
		return stats, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM documents").Scan(&stats.TotalDocuments); err != nil {
		return stats, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM chunks").Scan(&stats.TotalChunks); err != nil {
		return stats, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM chat_logs").Scan(&stats.TotalChats); err != nil {
		return stats, err
	}
	return stats, nil
}

func (s *mysqlStore) listDocumentsWithCounts(ctx context.Context) ([]AdminDocumentSummary, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT d.id, d.filename, d.category, d.topic, d.file_type, COUNT(c.id) AS chunk_count, d.created_at
		 FROM documents d
		 LEFT JOIN chunks c ON c.document_id = d.id
		 GROUP BY d.id, d.filename, d.category, d.topic, d.file_type, d.created_at
		 ORDER BY d.category ASC, d.filename ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var docs []AdminDocumentSummary
	for rows.Next() {
		var d AdminDocumentSummary
		if err := rows.Scan(&d.ID, &d.Filename, &d.Category, &d.Topic, &d.FileType, &d.ChunkCount, &d.CreatedAt); err != nil {
			return nil, err
		}
		docs = append(docs, d)
	}
	return docs, rows.Err()
}

func (s *mysqlStore) listRecentChatLogs(ctx context.Context, limit int) ([]ChatLogEntry, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT l.id, u.username, u.full_name, l.topic, l.question, l.answer, l.source, l.created_at
		 FROM chat_logs l
		 INNER JOIN users u ON u.id = l.user_id
		 ORDER BY l.id DESC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var logs []ChatLogEntry
	for rows.Next() {
		var item ChatLogEntry
		if err := rows.Scan(&item.ID, &item.Username, &item.FullName, &item.Topic, &item.Question, &item.Answer, &item.Source, &item.CreatedAt); err != nil {
			return nil, err
		}
		logs = append(logs, item)
	}
	return logs, rows.Err()
}

func (s *mysqlStore) getDocumentByID(ctx context.Context, docID uint64) (*DocumentRecord, error) {
	var d DocumentRecord
	err := s.db.QueryRowContext(ctx,
		`SELECT id, filename, filepath, file_type, category, topic, file_hash
		 FROM documents WHERE id = ?`,
		docID,
	).Scan(&d.ID, &d.Filename, &d.Filepath, &d.FileType, &d.Category, &d.Topic, &d.FileHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (s *mysqlStore) getDocumentChunkIDs(ctx context.Context, docID uint64) ([]uint64, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM chunks WHERE document_id = ?", docID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *mysqlStore) deleteDocumentByID(ctx context.Context, docID uint64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM documents WHERE id = ?", docID)
	return err
}
