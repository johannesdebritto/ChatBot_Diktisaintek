package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type fakeAuthStore struct {
	nextID   uint64
	users    map[uint64]*UserRecord
	sessions map[string]uint64
	logs     []ChatLogEntry
	docs     map[uint64]*DocumentRecord
}

func newFakeAuthStore() *fakeAuthStore {
	return &fakeAuthStore{
		nextID:   1,
		users:    make(map[uint64]*UserRecord),
		sessions: make(map[string]uint64),
		docs:     make(map[uint64]*DocumentRecord),
	}
}

func (f *fakeAuthStore) getUserByUsername(_ context.Context, username string) (*UserRecord, error) {
	for _, u := range f.users {
		if u.Username == username {
			cp := *u
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakeAuthStore) getUserByID(_ context.Context, id uint64) (*UserRecord, error) {
	u, ok := f.users[id]
	if !ok {
		return nil, nil
	}
	cp := *u
	return &cp, nil
}

func (f *fakeAuthStore) createUser(_ context.Context, username, fullName, passwordHash, role string) (*UserRecord, error) {
	id := f.nextID
	f.nextID++
	u := &UserRecord{
		ID:           id,
		Username:     username,
		FullName:     fullName,
		PasswordHash: passwordHash,
		Role:         role,
		IsActive:     true,
		CreatedAt:    time.Now(),
	}
	f.users[id] = u
	cp := *u
	return &cp, nil
}

func (f *fakeAuthStore) updateUserPassword(_ context.Context, userID uint64, passwordHash string) error {
	u, ok := f.users[userID]
	if !ok {
		return fmt.Errorf("not found")
	}
	u.PasswordHash = passwordHash
	return nil
}

func (f *fakeAuthStore) updateUserAdminFields(_ context.Context, userID uint64, fullName, role string, isActive bool) error {
	u, ok := f.users[userID]
	if !ok {
		return fmt.Errorf("not found")
	}
	u.FullName = fullName
	u.Role = role
	u.IsActive = isActive
	return nil
}

func (f *fakeAuthStore) deleteUser(_ context.Context, userID uint64) error {
	delete(f.users, userID)
	return nil
}

func (f *fakeAuthStore) listUsers(_ context.Context) ([]UserRecord, error) {
	out := make([]UserRecord, 0, len(f.users))
	for _, u := range f.users {
		out = append(out, *u)
	}
	return out, nil
}

func (f *fakeAuthStore) createSession(_ context.Context, tokenHash string, userID uint64, _ time.Time) error {
	f.sessions[tokenHash] = userID
	return nil
}

func (f *fakeAuthStore) getSessionUser(_ context.Context, tokenHash string) (*UserRecord, error) {
	uid, ok := f.sessions[tokenHash]
	if !ok {
		return nil, nil
	}
	u, ok := f.users[uid]
	if !ok || !u.IsActive {
		return nil, nil
	}
	cp := *u
	return &cp, nil
}

func (f *fakeAuthStore) deleteSession(_ context.Context, tokenHash string) error {
	delete(f.sessions, tokenHash)
	return nil
}

func (f *fakeAuthStore) saveChatLog(_ context.Context, userID uint64, topic, question, answer, source string) error {
	u := f.users[userID]
	uname := ""
	if u != nil {
		uname = u.Username
	}
	f.logs = append(f.logs, ChatLogEntry{
		ID:        uint64(len(f.logs) + 1),
		Username:  uname,
		Topic:     topic,
		Question:  question,
		Answer:    answer,
		Source:    source,
		CreatedAt: time.Now(),
	})
	return nil
}

func (f *fakeAuthStore) getAdminStats(_ context.Context) (AdminStats, error) {
	return AdminStats{
		TotalUsers: len(f.users),
		TotalChats: len(f.logs),
	}, nil
}

func (f *fakeAuthStore) listDocumentsWithCounts(_ context.Context) ([]AdminDocumentSummary, error) {
	return nil, nil
}

func (f *fakeAuthStore) listRecentChatLogs(_ context.Context, _ int) ([]ChatLogEntry, error) {
	return f.logs, nil
}

func (f *fakeAuthStore) getDocumentByID(_ context.Context, docID uint64) (*DocumentRecord, error) {
	d, ok := f.docs[docID]
	if !ok {
		return nil, nil
	}
	cp := *d
	return &cp, nil
}

func (f *fakeAuthStore) getDocumentChunkIDs(_ context.Context, _ uint64) ([]uint64, error) {
	return nil, nil
}

func (f *fakeAuthStore) deleteDocumentByID(_ context.Context, docID uint64) error {
	delete(f.docs, docID)
	return nil
}

func buildTestMux(srv *chatServer) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/login", srv.loginHandler)
	mux.HandleFunc("/api/register", srv.registerHandler)
	mux.HandleFunc("/api/logout", srv.logoutHandler)
	mux.HandleFunc("/api/me", srv.requireAuth(srv.meHandler))
	mux.HandleFunc("/api/me/password", srv.requireAuth(srv.changeOwnPasswordHandler))
	mux.HandleFunc("/api/chat", srv.requireAuth(srv.chatHandler))
	mux.HandleFunc("/api/admin/overview", srv.requireAdmin(srv.adminOverviewHandler))
	mux.HandleFunc("/api/admin/users", srv.requireAdmin(srv.adminUsersHandler))
	mux.HandleFunc("/api/admin/users/", srv.requireAdmin(srv.adminUserDetailHandler))
	mux.HandleFunc("/api/admin/upload", srv.requireAdmin(srv.adminUploadHandler))
	mux.HandleFunc("/api/admin/ingest", srv.requireAdmin(srv.adminIngestHandler))
	mux.HandleFunc("/api/admin/training-status", srv.requireAdmin(srv.adminTrainingStatusHandler))
	mux.HandleFunc("/api/admin/documents/", srv.requireAdmin(srv.adminDocumentDetailHandler))
	return mux
}

func doJSONReq(h http.Handler, method, path string, body any, cookies []*http.Cookie) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAuthRegisterLoginPasswordAndRBAC(t *testing.T) {
	store := newFakeAuthStore()
	adminHash, err := hashPassword("admin123")
	if err != nil {
		t.Fatalf("hashPassword: %v", err)
	}
	admin, _ := store.createUser(context.Background(), "admin", "Administrator", adminHash, "admin")

	srv := &chatServer{store: store}
	h := buildTestMux(srv)

	// Unauthenticated /api/me and /api/chat must be rejected with 401.
	if rec := doJSONReq(h, http.MethodGet, "/api/me", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/me, got %d", rec.Code)
	}
	if rec := doJSONReq(h, http.MethodPost, "/api/chat", map[string]string{"message": "halo"}, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/chat, got %d", rec.Code)
	}

	// Register regular user.
	regRec := doJSONReq(h, http.MethodPost, "/api/register", map[string]string{
		"username":  "Budi01",
		"full_name": "Budi",
		"password":  "rahasia123",
	}, nil)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 on register, got %d: %s", regRec.Code, regRec.Body.String())
	}
	userCookies := regRec.Result().Cookies()
	if len(userCookies) == 0 {
		t.Fatalf("expected session cookie after register")
	}

	// Regular user cannot access admin endpoints (403).
	if rec := doJSONReq(h, http.MethodGet, "/api/admin/overview", nil, userCookies); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin overview, got %d", rec.Code)
	}

	// Regular user can change their own password.
	pwRec := doJSONReq(h, http.MethodPost, "/api/me/password", map[string]string{
		"old_password": "rahasia123",
		"new_password": "passwordbaru",
	}, userCookies)
	if pwRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on password change, got %d: %s", pwRec.Code, pwRec.Body.String())
	}

	// Old password should now fail login, new password should succeed.
	if rec := doJSONReq(h, http.MethodPost, "/api/login", map[string]string{
		"username": "budi01",
		"password": "rahasia123",
	}, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for old password, got %d", rec.Code)
	}
	if rec := doJSONReq(h, http.MethodPost, "/api/login", map[string]string{
		"username": "budi01",
		"password": "passwordbaru",
	}, nil); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for new password, got %d", rec.Code)
	}

	// Admin login succeeds and accesses admin overview & user management.
	adminLogin := doJSONReq(h, http.MethodPost, "/api/login", map[string]string{
		"username": "admin",
		"password": "admin123",
	}, nil)
	if adminLogin.Code != http.StatusOK {
		t.Fatalf("expected 200 on admin login, got %d", adminLogin.Code)
	}
	adminCookies := adminLogin.Result().Cookies()

	if rec := doJSONReq(h, http.MethodGet, "/api/admin/overview", nil, adminCookies); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on admin overview, got %d: %s", rec.Code, rec.Body.String())
	}

	// Admin cannot delete themselves.
	if rec := doJSONReq(h, http.MethodDelete, fmt.Sprintf("/api/admin/users/%d", admin.ID), nil, adminCookies); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when admin deletes self, got %d", rec.Code)
	}

	// Admin creates another user and resets their password.
	createRec := doJSONReq(h, http.MethodPost, "/api/admin/users", map[string]string{
		"username":  "staf1",
		"full_name": "Staf Keuangan",
		"password":  "awal123",
		"role":      "user",
	}, adminCookies)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 on admin create user, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var createdPayload struct {
		User UserRecord `json:"user"`
	}
	_ = json.NewDecoder(createRec.Body).Decode(&createdPayload)

	resetRec := doJSONReq(h, http.MethodPatch, fmt.Sprintf("/api/admin/users/%d", createdPayload.User.ID), map[string]any{
		"password":  "reset456",
		"is_active": false,
	}, adminCookies)
	if resetRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on admin patch user, got %d: %s", resetRec.Code, resetRec.Body.String())
	}

	// Deactivated user cannot log in (403).
	if rec := doJSONReq(h, http.MethodPost, "/api/login", map[string]string{
		"username": "staf1",
		"password": "reset456",
	}, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for deactivated user login, got %d", rec.Code)
	}

	// Regular user cannot upload or delete documents (403).
	var mBuf bytes.Buffer
	mw := multipart.NewWriter(&mBuf)
	fw, _ := mw.CreateFormFile("file", "tes.txt")
	_, _ = fw.Write([]byte("halo"))
	mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/api/admin/upload", &mBuf)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	for _, c := range userCookies {
		upReq.AddCookie(c)
	}
	upRec := httptest.NewRecorder()
	h.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin upload, got %d", upRec.Code)
	}

	// Admin can check training status; regular user gets 403.
	if rec := doJSONReq(h, http.MethodGet, "/api/admin/training-status", nil, userCookies); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin training-status, got %d", rec.Code)
	}
	if rec := doJSONReq(h, http.MethodGet, "/api/admin/training-status", nil, adminCookies); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin training-status, got %d", rec.Code)
	}

	// Admin can delete a document record cleanly.
	store.docs[7] = &DocumentRecord{ID: 7, Filename: "contoh.pdf", Filepath: "Panduan/contoh.pdf"}
	if rec := doJSONReq(h, http.MethodDelete, "/api/admin/documents/7", nil, adminCookies); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on admin delete doc, got %d: %s", rec.Code, rec.Body.String())
	}
}
