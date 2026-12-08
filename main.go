package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"google.golang.org/genai"
)

const (
	defaultGeminiModel = "gemini-2.5-flash"
	defaultPort        = "8080"
	geminiTimeout      = 30 * time.Second
)

// ChatRequest represents the incoming JSON payload for /api/chat.
type ChatRequest struct {
	Message string `json:"message"`
}

// ChatResponse represents the JSON payload returned by /api/chat.
type ChatResponse struct {
	Reply  string `json:"reply"`
	Source string `json:"source,omitempty"`
}

type chatServer struct {
	client *genai.Client
	model  string
}

func writeJSON(w http.ResponseWriter, status int, payload ChatResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("gagal menulis response JSON: %v", err)
	}
}

func (s *chatServer) chatHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, ChatResponse{
			Reply: "Method not allowed",
		})
		return
	}

	var req ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ChatResponse{
			Reply: "Invalid request body",
		})
		return
	}

	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		writeJSON(w, http.StatusBadRequest, ChatResponse{
			Reply: "Pesan tidak boleh kosong",
		})
		return
	}

	if s.client == nil {
		writeJSON(w, http.StatusInternalServerError, ChatResponse{
			Reply: "GEMINI_API_KEY belum dikonfigurasi pada file .env atau environment variable.",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), geminiTimeout)
	defer cancel()

	result, err := s.client.Models.GenerateContent(ctx, s.model, genai.Text(msg), nil)
	if err != nil {
		log.Printf("error memanggil Gemini API: %v", err)
		writeJSON(w, http.StatusBadGateway, ChatResponse{
			Reply: "Gagal mendapatkan respons dari Gemini API.",
		})
		return
	}

	reply := strings.TrimSpace(result.Text())
	if reply == "" {
		writeJSON(w, http.StatusBadGateway, ChatResponse{
			Reply: "Gemini API mengembalikan respons kosong.",
		})
		return
	}

	writeJSON(w, http.StatusOK, ChatResponse{
		Reply:  reply,
		Source: fmt.Sprintf("Gemini API (%s)", s.model),
	})
}

func newChatServer(ctx context.Context) *chatServer {
	model := strings.TrimSpace(os.Getenv("GEMINI_MODEL"))
	if model == "" {
		model = defaultGeminiModel
	}

	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	if apiKey == "" {
		log.Println("PERINGATAN: GEMINI_API_KEY belum diset. Pastikan file .env sudah diisi.")
		return &chatServer{model: model}
	}

	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
	})
	if err != nil {
		log.Printf("PERINGATAN: gagal menginisialisasi Gemini client: %v", err)
		return &chatServer{model: model}
	}

	return &chatServer{
		client: client,
		model:  model,
	}
}

func main() {
	if err := godotenv.Load(); err != nil {
		log.Printf("Info: file .env tidak dimuat (%v), menggunakan environment variable sistem jika tersedia.", err)
	}

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = defaultPort
	}

	srv := newChatServer(context.Background())

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir("./web")))
	mux.HandleFunc("/api/chat", srv.chatHandler)

	addr := ":" + port
	fmt.Printf("Server berjalan di http://localhost:%s (model: %s)\n", port, srv.model)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal("Error server:", err)
	}
}
