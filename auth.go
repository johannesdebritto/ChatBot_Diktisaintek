package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	sessionCookieName = "chatbot_session"
	sessionDuration   = 7 * 24 * time.Hour
)

type contextKey string

const userContextKey contextKey = "auth_user"

var usernameRegex = regexp.MustCompile(`^[a-zA-Z0-9._-]{3,32}$`)

type authStore interface {
	getUserByUsername(ctx context.Context, username string) (*UserRecord, error)
	getUserByID(ctx context.Context, id uint64) (*UserRecord, error)
	createUser(ctx context.Context, username, fullName, passwordHash, role string) (*UserRecord, error)
	updateUserPassword(ctx context.Context, userID uint64, passwordHash string) error
	updateUserAdminFields(ctx context.Context, userID uint64, fullName, role string, isActive bool) error
	deleteUser(ctx context.Context, userID uint64) error
	listUsers(ctx context.Context) ([]UserRecord, error)
	createSession(ctx context.Context, tokenHash string, userID uint64, expiresAt time.Time) error
	getSessionUser(ctx context.Context, tokenHash string) (*UserRecord, error)
	deleteSession(ctx context.Context, tokenHash string) error
	saveChatLog(ctx context.Context, userID uint64, topic, question, answer, source string) error
	getAdminStats(ctx context.Context) (AdminStats, error)
	listDocumentsWithCounts(ctx context.Context) ([]AdminDocumentSummary, error)
	listRecentChatLogs(ctx context.Context, limit int) ([]ChatLogEntry, error)
	getDocumentByID(ctx context.Context, docID uint64) (*DocumentRecord, error)
	getDocumentChunkIDs(ctx context.Context, docID uint64) ([]uint64, error)
	deleteDocumentByID(ctx context.Context, docID uint64) error
}

func hashPassword(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func verifyPassword(hash, password string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

func generateSessionToken() (rawToken, tokenHash string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	rawToken = hex.EncodeToString(buf)
	tokenHash = hashSessionToken(rawToken)
	return rawToken, tokenHash, nil
}

func hashSessionToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func isRequestHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, rawToken string, expiresAt time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Expires:  expiresAt,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isRequestHTTPS(r),
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isRequestHTTPS(r),
	})
}

func writeJSONPayload(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("gagal menulis JSON: %v", err)
	}
}

func currentUserFromContext(ctx context.Context) *UserRecord {
	u, _ := ctx.Value(userContextKey).(*UserRecord)
	return u
}

func validatePasswordInput(pw string) string {
	if len(pw) < 6 {
		return "Password minimal 6 karakter."
	}
	if len([]byte(pw)) > 72 {
		return "Password maksimal 72 byte."
	}
	return ""
}

func (s *chatServer) authenticateRequest(r *http.Request) (*UserRecord, string) {
	if s.store == nil {
		return nil, ""
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return nil, ""
	}
	tokenHash := hashSessionToken(strings.TrimSpace(c.Value))
	u, err := s.store.getSessionUser(r.Context(), tokenHash)
	if err != nil {
		log.Printf("error cek sesi: %v", err)
		return nil, ""
	}
	return u, tokenHash
}

func (s *chatServer) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.store == nil {
			writeJSONPayload(w, http.StatusServiceUnavailable, map[string]string{
				"error": "Database belum terhubung.",
				"reply": "Database MySQL belum terhubung. Pastikan Docker Compose sudah menyala.",
			})
			return
		}
		user, _ := s.authenticateRequest(r)
		if user == nil {
			writeJSONPayload(w, http.StatusUnauthorized, map[string]string{
				"error": "Sesi tidak valid atau sudah berakhir. Silakan login terlebih dahulu.",
				"reply": "Silakan login terlebih dahulu untuk menggunakan chatbot.",
			})
			return
		}
		ctx := context.WithValue(r.Context(), userContextKey, user)
		next(w, r.WithContext(ctx))
	}
}

func (s *chatServer) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		user := currentUserFromContext(r.Context())
		if user == nil || user.Role != "admin" {
			writeJSONPayload(w, http.StatusForbidden, map[string]string{
				"error": "Akses ditolak. Fitur ini khusus Admin.",
			})
			return
		}
		next(w, r)
	})
}

func (s *chatServer) issueUserSession(w http.ResponseWriter, r *http.Request, user *UserRecord) error {
	rawToken, tokenHash, err := generateSessionToken()
	if err != nil {
		return err
	}
	expiresAt := time.Now().Add(sessionDuration)
	if err := s.store.createSession(r.Context(), tokenHash, user.ID, expiresAt); err != nil {
		return err
	}
	setSessionCookie(w, r, rawToken, expiresAt)
	return nil
}

func (s *chatServer) loginHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	if s.store == nil {
		writeJSONPayload(w, http.StatusServiceUnavailable, map[string]string{"error": "Database MySQL belum terhubung."})
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Format request tidak valid."})
		return
	}

	username := strings.ToLower(strings.TrimSpace(req.Username))
	if username == "" || req.Password == "" {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Username dan password wajib diisi."})
		return
	}

	user, err := s.store.getUserByUsername(r.Context(), username)
	if err != nil {
		log.Printf("error login query: %v", err)
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Terjadi kesalahan server."})
		return
	}
	if user == nil || !verifyPassword(user.PasswordHash, req.Password) {
		writeJSONPayload(w, http.StatusUnauthorized, map[string]string{"error": "Username atau password salah."})
		return
	}
	if !user.IsActive {
		writeJSONPayload(w, http.StatusForbidden, map[string]string{"error": "Akun Anda dinonaktifkan oleh Admin."})
		return
	}

	if err := s.issueUserSession(w, r, user); err != nil {
		log.Printf("error buat sesi: %v", err)
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal membuat sesi login."})
		return
	}

	writeJSONPayload(w, http.StatusOK, map[string]any{"user": user})
}

func (s *chatServer) registerHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	if s.store == nil {
		writeJSONPayload(w, http.StatusServiceUnavailable, map[string]string{"error": "Database MySQL belum terhubung."})
		return
	}

	var req struct {
		Username string `json:"username"`
		FullName string `json:"full_name"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Format request tidak valid."})
		return
	}

	username := strings.ToLower(strings.TrimSpace(req.Username))
	fullName := strings.TrimSpace(req.FullName)
	if !usernameRegex.MatchString(username) {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{
			"error": "Username harus 3-32 karakter (huruf, angka, titik, garis bawah, atau strip).",
		})
		return
	}
	if msg := validatePasswordInput(req.Password); msg != "" {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	if fullName == "" {
		fullName = username
	}

	existing, err := s.store.getUserByUsername(r.Context(), username)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal mengecek username."})
		return
	}
	if existing != nil {
		writeJSONPayload(w, http.StatusConflict, map[string]string{"error": "Username sudah terdaftar, silakan pilih yang lain."})
		return
	}

	hash, err := hashPassword(req.Password)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memproses password."})
		return
	}

	user, err := s.store.createUser(r.Context(), username, fullName, hash, "user")
	if err != nil {
		log.Printf("error createUser: %v", err)
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal mendaftarkan akun."})
		return
	}

	if err := s.issueUserSession(w, r, user); err != nil {
		log.Printf("error sesi register: %v", err)
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Akun dibuat, namun gagal membuat sesi login."})
		return
	}

	writeJSONPayload(w, http.StatusCreated, map[string]any{"user": user})
}

func (s *chatServer) logoutHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	if _, tokenHash := s.authenticateRequest(r); tokenHash != "" && s.store != nil {
		_ = s.store.deleteSession(r.Context(), tokenHash)
	}
	clearSessionCookie(w, r)
	writeJSONPayload(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *chatServer) meHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	user := currentUserFromContext(r.Context())
	writeJSONPayload(w, http.StatusOK, map[string]any{"user": user})
}

func (s *chatServer) changeOwnPasswordHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	user := currentUserFromContext(r.Context())
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Format request tidak valid."})
		return
	}
	if !verifyPassword(user.PasswordHash, req.OldPassword) {
		writeJSONPayload(w, http.StatusUnauthorized, map[string]string{"error": "Password lama tidak sesuai."})
		return
	}
	if msg := validatePasswordInput(req.NewPassword); msg != "" {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}

	hash, err := hashPassword(req.NewPassword)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memproses password baru."})
		return
	}
	if err := s.store.updateUserPassword(r.Context(), user.ID, hash); err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal menyimpan password baru."})
		return
	}
	writeJSONPayload(w, http.StatusOK, map[string]string{"message": "Password berhasil diperbarui."})
}

func (s *chatServer) adminOverviewHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	ctx := r.Context()
	stats, err := s.store.getAdminStats(ctx)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memuat statistik."})
		return
	}
	users, err := s.store.listUsers(ctx)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memuat daftar user."})
		return
	}
	docs, err := s.store.listDocumentsWithCounts(ctx)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memuat daftar dokumen."})
		return
	}
	logs, err := s.store.listRecentChatLogs(ctx, 30)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memuat log chat."})
		return
	}
	writeJSONPayload(w, http.StatusOK, map[string]any{
		"stats":     stats,
		"users":     users,
		"documents": docs,
		"logs":      logs,
	})
}

func (s *chatServer) adminUsersHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		users, err := s.store.listUsers(r.Context())
		if err != nil {
			writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memuat daftar user."})
			return
		}
		writeJSONPayload(w, http.StatusOK, map[string]any{"users": users})
	case http.MethodPost:
		var req struct {
			Username string `json:"username"`
			FullName string `json:"full_name"`
			Password string `json:"password"`
			Role     string `json:"role"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Format request tidak valid."})
			return
		}
		username := strings.ToLower(strings.TrimSpace(req.Username))
		fullName := strings.TrimSpace(req.FullName)
		role := strings.ToLower(strings.TrimSpace(req.Role))
		if role == "" {
			role = "user"
		}
		if role != "user" && role != "admin" {
			writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Role harus 'user' atau 'admin'."})
			return
		}
		if !usernameRegex.MatchString(username) {
			writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Username harus 3-32 karakter (huruf, angka, ., _, -)."})
			return
		}
		if msg := validatePasswordInput(req.Password); msg != "" {
			writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": msg})
			return
		}
		if fullName == "" {
			fullName = username
		}

		existing, err := s.store.getUserByUsername(r.Context(), username)
		if err != nil {
			writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memeriksa username."})
			return
		}
		if existing != nil {
			writeJSONPayload(w, http.StatusConflict, map[string]string{"error": "Username sudah digunakan."})
			return
		}

		hash, err := hashPassword(req.Password)
		if err != nil {
			writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal meng-hash password."})
			return
		}
		created, err := s.store.createUser(r.Context(), username, fullName, hash, role)
		if err != nil {
			writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal membuat user baru."})
			return
		}
		writeJSONPayload(w, http.StatusCreated, map[string]any{"user": created})
	default:
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
	}
}

func (s *chatServer) adminUserDetailHandler(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimPrefix(r.URL.Path, "/api/admin/users/")
	targetID, err := strconv.ParseUint(strings.TrimSpace(idStr), 10, 64)
	if err != nil || targetID == 0 {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "ID user tidak valid."})
		return
	}

	adminUser := currentUserFromContext(r.Context())
	target, err := s.store.getUserByID(r.Context(), targetID)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal mengambil data user."})
		return
	}
	if target == nil {
		writeJSONPayload(w, http.StatusNotFound, map[string]string{"error": "User tidak ditemukan."})
		return
	}

	switch r.Method {
	case http.MethodPatch:
		var req struct {
			FullName *string `json:"full_name"`
			Role     *string `json:"role"`
			IsActive *bool   `json:"is_active"`
			Password *string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Format request tidak valid."})
			return
		}

		newFullName := target.FullName
		if req.FullName != nil && strings.TrimSpace(*req.FullName) != "" {
			newFullName = strings.TrimSpace(*req.FullName)
		}
		newRole := target.Role
		if req.Role != nil {
			rVal := strings.ToLower(strings.TrimSpace(*req.Role))
			if rVal != "user" && rVal != "admin" {
				writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Role harus 'user' atau 'admin'."})
				return
			}
			newRole = rVal
		}
		newActive := target.IsActive
		if req.IsActive != nil {
			newActive = *req.IsActive
		}

		if target.ID == adminUser.ID {
			if newRole != "admin" {
				writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Admin tidak dapat menurunkan role dirinya sendiri."})
				return
			}
			if !newActive {
				writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Admin tidak dapat menonaktifkan akunnya sendiri."})
				return
			}
		}

		if err := s.store.updateUserAdminFields(r.Context(), target.ID, newFullName, newRole, newActive); err != nil {
			writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memperbarui data user."})
			return
		}

		if req.Password != nil && *req.Password != "" {
			if msg := validatePasswordInput(*req.Password); msg != "" {
				writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": msg})
				return
			}
			hash, err := hashPassword(*req.Password)
			if err != nil {
				writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memperbarui password."})
				return
			}
			if err := s.store.updateUserPassword(r.Context(), target.ID, hash); err != nil {
				writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal menyimpan password baru."})
				return
			}
		}

		updated, _ := s.store.getUserByID(r.Context(), target.ID)
		writeJSONPayload(w, http.StatusOK, map[string]any{"user": updated})

	case http.MethodDelete:
		if target.ID == adminUser.ID {
			writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "Admin tidak dapat menghapus akunnya sendiri."})
			return
		}
		if err := s.store.deleteUser(r.Context(), target.ID); err != nil {
			writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal menghapus user."})
			return
		}
		writeJSONPayload(w, http.StatusOK, map[string]string{"status": "deleted"})

	default:
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
	}
}

func allowedUploadCategory(cat string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "", "panduan":
		return "Panduan", true
	case "pedoman":
		return "pedoman", true
	case "peraturan":
		return "peraturan", true
	case "qna":
		return "qna", true
	case "umum":
		return "umum", true
	default:
		return "", false
	}
}

func allowedUploadTopic(topic string) string {
	switch strings.ToLower(strings.TrimSpace(topic)) {
	case "perencanaan", "pelaksanaan", "pelaporan", "umum":
		return strings.ToLower(strings.TrimSpace(topic))
	default:
		return ""
	}
}

func (s *chatServer) adminUploadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	if s.ai == nil || s.mysql == nil || s.qdrant == nil {
		writeJSONPayload(w, http.StatusServiceUnavailable, map[string]string{
			"error": "Layanan AI, MySQL, atau Qdrant belum terhubung.",
		})
		return
	}
	if errMsg := s.ai.embedReadyError(); errMsg != "" {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": errMsg})
		return
	}

	const maxUploadBytes = 50 << 20 // 50 MB
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{
			"error": "Gagal membaca file upload (pastikan ukuran maksimal 50 MB).",
		})
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{
			"error": "File wajib dipilih sebelum upload.",
		})
		return
	}
	defer file.Close()

	safeName := filepath.Base(strings.TrimSpace(header.Filename))
	if safeName == "" || safeName == "." || safeName == ".." || !isSupportedDoc(safeName) {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{
			"error": "Format file harus .pdf, .docx, .pptx, .txt, atau .md.",
		})
		return
	}

	folderName, ok := allowedUploadCategory(r.FormValue("category"))
	if !ok {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{
			"error": "Kategori harus panduan, pedoman, peraturan, qna, atau umum.",
		})
		return
	}
	topicOverride := allowedUploadTopic(r.FormValue("topic"))

	dataRoot := s.dataDir
	if dataRoot == "" {
		dataRoot = defaultDataDir
	}

	targetDir := dataRoot
	if folderName != "umum" {
		targetDir = filepath.Join(dataRoot, folderName)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal membuat folder tujuan."})
		return
	}

	destPath := filepath.Join(targetDir, safeName)
	outFile, err := os.Create(destPath)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal menyimpan file ke server."})
		return
	}
	if _, err := io.Copy(outFile, file); err != nil {
		outFile.Close()
		_ = os.Remove(destPath)
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal menulis isi file."})
		return
	}
	outFile.Close()

	if getTrainingStatus().Running {
		writeJSONPayload(w, http.StatusConflict, map[string]string{
			"error": "Masih ada proses training lain yang sedang berjalan. Mohon tunggu hingga selesai.",
		})
		return
	}

	setTrainingStatus(trainingStatus{
		Running:     true,
		CurrentFile: safeName,
		Progress:    "Menyiapkan ekstraksi teks...",
		Message:     fmt.Sprintf("File '%s' diterima. Memulai training RAG...", safeName),
	})

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()

		ingestMu.Lock()
		collectionReady := false
		status, chunkCount, _, ingestErr := ingestSingleFile(
			ctx, dataRoot, destPath, strings.ToLower(folderName), topicOverride,
			true, false, s.ai, s.mysql, s.qdrant, &collectionReady,
		)
		ingestMu.Unlock()

		if ingestErr != nil {
			log.Printf("error training upload %s: %v", destPath, ingestErr)
			setTrainingStatus(trainingStatus{
				Running:     false,
				Success:     false,
				CurrentFile: safeName,
				Error:       fmt.Sprintf("File tersimpan, namun gagal ditraining ke RAG: %v", ingestErr),
			})
			return
		}
		if status == "empty" || chunkCount == 0 {
			setTrainingStatus(trainingStatus{
				Running:     false,
				Success:     false,
				CurrentFile: safeName,
				Error:       "File tidak mengandung teks yang dapat dibaca untuk RAG.",
			})
			return
		}

		setTrainingStatus(trainingStatus{
			Running:     false,
			Success:     true,
			CurrentFile: safeName,
			Progress:    "Selesai",
			Message:     fmt.Sprintf("File '%s' berhasil diupload & ditraining (%d potongan teks).", safeName, chunkCount),
		})
	}()

	writeJSONPayload(w, http.StatusAccepted, map[string]any{
		"status":  "running",
		"message": fmt.Sprintf("File '%s' tersimpan, sedang proses training di background...", safeName),
	})
}

func (s *chatServer) adminIngestHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	if s.ai == nil || s.mysql == nil || s.qdrant == nil {
		writeJSONPayload(w, http.StatusServiceUnavailable, map[string]string{
			"error": "Layanan AI, MySQL, atau Qdrant belum terhubung.",
		})
		return
	}
	if errMsg := s.ai.embedReadyError(); errMsg != "" {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": errMsg})
		return
	}
	if getTrainingStatus().Running {
		writeJSONPayload(w, http.StatusConflict, map[string]string{
			"error": "Masih ada proses training lain yang sedang berjalan. Mohon tunggu hingga selesai.",
		})
		return
	}

	dataRoot := s.dataDir
	if dataRoot == "" {
		dataRoot = defaultDataDir
	}

	setTrainingStatus(trainingStatus{
		Running:     true,
		CurrentFile: "folder data/",
		Progress:    "Memindai file baru...",
		Message:     "Memulai pemindaian & training folder data/ di background...",
	})

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()

		summary, err := runIngest(ctx, dataRoot, "", false, false, s.ai, s.mysql, s.qdrant)
		if err != nil {
			setTrainingStatus(trainingStatus{
				Running: false,
				Success: false,
				Error:   err.Error(),
			})
			return
		}

		setTrainingStatus(trainingStatus{
			Running:  false,
			Success:  true,
			Progress: "Selesai",
			Message: fmt.Sprintf("Training folder data selesai: %d diproses, %d sudah ada/dilewati, %d gagal.",
				summary.Processed, summary.Skipped, summary.Failed),
		})
	}()

	writeJSONPayload(w, http.StatusAccepted, map[string]any{
		"status":  "running",
		"message": "Pemindaian & training folder data/ berjalan di background...",
	})
}

func (s *chatServer) adminTrainingStatusHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	writeJSONPayload(w, http.StatusOK, getTrainingStatus())
}

func (s *chatServer) adminDocumentDetailHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSONPayload(w, http.StatusMethodNotAllowed, map[string]string{"error": "Method not allowed"})
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/api/admin/documents/")
	docID, err := strconv.ParseUint(strings.TrimSpace(idStr), 10, 64)
	if err != nil || docID == 0 {
		writeJSONPayload(w, http.StatusBadRequest, map[string]string{"error": "ID dokumen tidak valid."})
		return
	}

	doc, err := s.store.getDocumentByID(r.Context(), docID)
	if err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal memeriksa dokumen."})
		return
	}
	if doc == nil {
		writeJSONPayload(w, http.StatusNotFound, map[string]string{"error": "Dokumen tidak ditemukan."})
		return
	}

	chunkIDs, err := s.store.getDocumentChunkIDs(r.Context(), docID)
	if err == nil && len(chunkIDs) > 0 && s.qdrant != nil {
		if qErr := s.qdrant.deletePoints(r.Context(), chunkIDs); qErr != nil {
			log.Printf("peringatan hapus Qdrant doc %d: %v", docID, qErr)
		}
	}

	if err := s.store.deleteDocumentByID(r.Context(), docID); err != nil {
		writeJSONPayload(w, http.StatusInternalServerError, map[string]string{"error": "Gagal menghapus dokumen dari MySQL."})
		return
	}

	// Hapus juga file fisiknya di dalam DATA_DIR jika ada agar tidak terindeks ulang saat scan.
	if s.dataDir != "" && doc.Filepath != "" {
		absRoot, rootErr := filepath.Abs(s.dataDir)
		absTarget, tgtErr := filepath.Abs(filepath.Join(s.dataDir, filepath.FromSlash(doc.Filepath)))
		if rootErr == nil && tgtErr == nil {
			if rel, relErr := filepath.Rel(absRoot, absTarget); relErr == nil && !strings.HasPrefix(rel, "..") {
				_ = os.Remove(absTarget)
			}
		}
	}

	writeJSONPayload(w, http.StatusOK, map[string]string{
		"message": fmt.Sprintf("Dokumen '%s' berhasil dihapus dari RAG.", doc.Filename),
	})
}
