package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const (
	defaultGeminiModel = "gemini-3.5-flash-lite"
	defaultPort        = "8080"
	defaultDataDir     = "./data"
	ragRequestTimeout  = 45 * time.Second
	ragTopK            = 6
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
	ai     *aiProvider
	mysql  *mysqlStore
	qdrant *qdrantClient
}

const ragSystemInstruction = `Anda adalah asisten AI resmi untuk layanan informasi dan konsultasi anggaran yang berfokus pada 3 domain utama:
1. Perencanaan Anggaran
2. Pelaksanaan Anggaran
3. Pelaporan Keuangan atas Anggaran

Aturan ketat yang WAJIB Anda patuhi:
- Jawab pertanyaan pengguna HANYA berdasarkan kutipan dokumen referensi (Peraturan, Pedoman, dan QnA) yang diberikan pada pesan pengguna.
- DILARANG mengarang, menebak, atau menambahkan peraturan, pasal, nominal, atau prosedur yang tidak tertulis pada referensi.
- Jika informasi yang ditanyakan tidak ditemukan atau tidak cukup jelas pada referensi yang tersedia, katakan dengan jujur dan sopan: "Maaf, informasi tersebut tidak ditemukan dalam dokumen referensi anggaran yang tersedia saat ini."
- Gunakan bahasa Indonesia yang jelas, sopan, terstruktur, dan sebutkan dasar peraturan/pedoman bila tercantum pada referensi.`

func writeJSON(w http.ResponseWriter, status int, payload ChatResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("gagal menulis response JSON: %v", err)
	}
}

func formatRAGPrompt(question string, chunks []RetrievedChunk) string {
	var sb strings.Builder
	sb.WriteString("Berikut adalah kutipan dokumen referensi resmi dari basis pengetahuan:\n\n")
	for i, c := range chunks {
		sb.WriteString(fmt.Sprintf("[Referensi %d | Kategori: %s | Topik: %s | File: %s | Bagian: %s]\n",
			i+1, c.Category, c.Topic, c.Filename, c.PageOrSection))
		sb.WriteString(c.Content)
		sb.WriteString("\n\n---\n\n")
	}
	sb.WriteString("Pertanyaan Pengguna:\n")
	sb.WriteString(question)
	return sb.String()
}

func formatSources(chunks []RetrievedChunk) string {
	seen := make(map[string]bool)
	var labels []string
	for _, c := range chunks {
		label := c.Filename
		if c.PageOrSection != "" {
			label = fmt.Sprintf("%s (%s)", c.Filename, c.PageOrSection)
		}
		if seen[label] {
			continue
		}
		seen[label] = true
		labels = append(labels, label)
		if len(labels) >= 4 {
			break
		}
	}
	return strings.Join(labels, "; ")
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

	if s.ai == nil {
		writeJSON(w, http.StatusInternalServerError, ChatResponse{
			Reply: "Provider AI belum siap.",
		})
		return
	}
	if errMsg := s.ai.embedReadyError(); errMsg != "" {
		writeJSON(w, http.StatusInternalServerError, ChatResponse{
			Reply: errMsg,
		})
		return
	}
	if errMsg := s.ai.chatReadyError(); errMsg != "" {
		writeJSON(w, http.StatusInternalServerError, ChatResponse{
			Reply: errMsg,
		})
		return
	}
	if s.mysql == nil || s.qdrant == nil {
		writeJSON(w, http.StatusServiceUnavailable, ChatResponse{
			Reply: "Database RAG (MySQL / Qdrant) belum terhubung. Pastikan Docker Compose sudah menyala.",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), ragRequestTimeout)
	defer cancel()

	queryVectors, err := embedTexts(ctx, s.ai, "RETRIEVAL_QUERY", []string{msg})
	if err != nil {
		log.Printf("error embedding pertanyaan (%s): %v", s.ai.activeEmbedLabel(), err)
		writeJSON(w, http.StatusBadGateway, ChatResponse{
			Reply: "Gagal memproses embedding pertanyaan.",
		})
		return
	}

	hits, err := s.qdrant.search(ctx, queryVectors[0], ragTopK)
	if err != nil {
		log.Printf("error search Qdrant: %v", err)
		writeJSON(w, http.StatusBadGateway, ChatResponse{
			Reply: "Gagal mencari referensi di Qdrant. Pastikan collection sudah dibuat dengan proses ingestion.",
		})
		return
	}

	if len(hits) == 0 {
		writeJSON(w, http.StatusOK, ChatResponse{
			Reply:  "Maaf, belum ditemukan dokumen referensi yang sesuai di database RAG. Pastikan dokumen sudah diproses terlebih dahulu.",
			Source: "RAG (MySQL + Qdrant)",
		})
		return
	}

	ids := make([]uint64, len(hits))
	scoreByID := make(map[uint64]float64, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
		scoreByID[h.ID] = h.Score
	}

	chunks, err := s.mysql.fetchChunksByIDs(ctx, ids)
	if err != nil {
		log.Printf("error ambil chunk dari MySQL: %v", err)
		writeJSON(w, http.StatusInternalServerError, ChatResponse{
			Reply: "Gagal mengambil teks referensi dari MySQL.",
		})
		return
	}

	if len(chunks) == 0 {
		writeJSON(w, http.StatusOK, ChatResponse{
			Reply:  "Maaf, data referensi di MySQL untuk hasil pencarian tidak ditemukan. Coba jalankan ulang proses ingestion.",
			Source: "RAG (MySQL + Qdrant)",
		})
		return
	}

	for i := range chunks {
		chunks[i].Score = scoreByID[chunks[i].ChunkID]
	}

	prompt := formatRAGPrompt(msg, chunks)
	reply, err := s.ai.generateReply(ctx, ragSystemInstruction, prompt)
	if err != nil {
		log.Printf("error memanggil AI (%s): %v", s.ai.activeChatLabel(), err)
		writeJSON(w, http.StatusBadGateway, ChatResponse{
			Reply: "Gagal mendapatkan respons dari API AI.",
		})
		return
	}

	if reply == "" {
		writeJSON(w, http.StatusBadGateway, ChatResponse{
			Reply: "API AI mengembalikan respons kosong.",
		})
		return
	}

	writeJSON(w, http.StatusOK, ChatResponse{
		Reply:  reply,
		Source: formatSources(chunks),
	})
}

func main() {
	ingestFlag := flag.Bool("ingest", false, "Ekstrak dokumen di folder data, simpan ke MySQL, dan indeks vektor ke Qdrant")
	forceFlag := flag.Bool("force", false, "Proses ulang semua dokumen walaupun hash file belum berubah")
	dryRunFlag := flag.Bool("dry-run", false, "Simulasikan ekstraksi & chunking dokumen tanpa menyimpan ke database/API")
	filterFlag := flag.String("filter", "", "Filter sebagian nama file saat menjalankan -ingest (opsional)")
	dataDirFlag := flag.String("data", "", "Lokasi folder dokumen referensi (default dari DATA_DIR atau ./data)")
	flag.Parse()

	if err := godotenv.Load(); err != nil {
		log.Printf("Info: file .env tidak dimuat (%v), menggunakan environment variable sistem jika tersedia.", err)
	}

	ctx := context.Background()
	port := envOrDefault("PORT", defaultPort)
	dataDir := strings.TrimSpace(*dataDirFlag)
	if dataDir == "" {
		dataDir = envOrDefault("DATA_DIR", defaultDataDir)
	}

	if *ingestFlag && *dryRunFlag {
		if err := runIngest(ctx, dataDir, *filterFlag, *forceFlag, true, nil, nil, nil); err != nil {
			log.Fatalf("Dry-run ingestion gagal: %v", err)
		}
		return
	}

	ai := newAIProviderFromEnv(ctx)
	if msg := ai.chatReadyError(); msg != "" {
		log.Printf("PERINGATAN Chat AI: %s", msg)
	}
	if msg := ai.embedReadyError(); msg != "" {
		log.Printf("PERINGATAN Embedding AI: %s", msg)
	}

	mysql, err := newMySQLStore(ctx)
	if err != nil {
		log.Printf("PERINGATAN: gagal terhubung ke MySQL: %v", err)
	}
	defer mysql.close()

	qdrant := newQdrantClientFromEnv()
	if err := qdrant.ping(ctx); err != nil {
		log.Printf("PERINGATAN: gagal terhubung ke Qdrant: %v", err)
		qdrant = nil
	}

	if *ingestFlag {
		if err := runIngest(ctx, dataDir, *filterFlag, *forceFlag, false, ai, mysql, qdrant); err != nil {
			log.Fatalf("Ingestion gagal: %v", err)
		}
		return
	}

	if mysql != nil {
		if totalChunks, countErr := mysql.countChunks(ctx); countErr == nil {
			fmt.Printf("MySQL terhubung (%d potongan teks terindeks).\n", totalChunks)
			if totalChunks == 0 {
				fmt.Println("Info: belum ada data RAG terindeks. Jalankan 'go run . -ingest' untuk memproses dokumen di folder data.")
			}
		}
	}
	if qdrant != nil {
		fmt.Printf("Qdrant terhubung (%s, collection: %s).\n", qdrant.baseURL, qdrant.collection)
	}

	srv := &chatServer{
		ai:     ai,
		mysql:  mysql,
		qdrant: qdrant,
	}

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir("./web")))
	mux.HandleFunc("/api/chat", srv.chatHandler)

	addr := ":" + port
	fmt.Printf("Server berjalan di http://localhost:%s (chat: %s, embedding: %s)\n",
		port, ai.activeChatLabel(), ai.activeEmbedLabel())
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal("Error server:", err)
	}
}
