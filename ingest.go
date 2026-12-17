package main

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultEmbeddingModel = "gemini-embedding-001"
	defaultVectorDim      = 768
	geminiEmbedBatchSize  = 20
	sumopodEmbedBatchSize = 50
	chunkMaxRunes         = 1200
	chunkOverlapRunes     = 200
)

type ingestSummary struct {
	Processed int `json:"processed"`
	Skipped   int `json:"skipped"`
	Failed    int `json:"failed"`
}

type trainingStatus struct {
	Running     bool   `json:"running"`
	Success     bool   `json:"success"`
	CurrentFile string `json:"current_file"`
	Progress    string `json:"progress"`
	Message     string `json:"message"`
	Error       string `json:"error,omitempty"`
}

var (
	ingestMu         sync.Mutex
	trainingStatusMu sync.RWMutex
	currentTraining  trainingStatus
)

func setTrainingStatus(st trainingStatus) {
	trainingStatusMu.Lock()
	currentTraining = st
	trainingStatusMu.Unlock()
}

func updateTrainingProgress(file, progress, message string) {
	trainingStatusMu.Lock()
	if file != "" {
		currentTraining.CurrentFile = file
	}
	if progress != "" {
		currentTraining.Progress = progress
	}
	if message != "" {
		currentTraining.Message = message
	}
	trainingStatusMu.Unlock()
}

func getTrainingStatus() trainingStatus {
	trainingStatusMu.RLock()
	defer trainingStatusMu.RUnlock()
	return currentTraining
}

func embedTuningForProvider(ai *aiProvider) (batchSize int, pause time.Duration) {
	if ai != nil && ai.embedProvider == "sumopod" {
		return sumopodEmbedBatchSize, 200 * time.Millisecond
	}
	return geminiEmbedBatchSize, 1500 * time.Millisecond
}

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	return strings.Contains(msg, "429") || strings.Contains(msg, "RESOURCE_EXHAUSTED") || strings.Contains(msg, "QUOTA")
}

func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	if strings.Contains(msg, "HTTP 400") || strings.Contains(msg, "HTTP 401") ||
		strings.Contains(msg, "HTTP 403") || strings.Contains(msg, "HTTP 404") ||
		strings.Contains(msg, "INVALID_ARGUMENT") || strings.Contains(msg, "UNAUTHENTICATED") {
		return false
	}
	return true
}

func embedTexts(ctx context.Context, ai *aiProvider, taskType string, texts []string) ([][]float32, error) {
	return embedTextsWithProgress(ctx, ai, taskType, texts, nil)
}

func embedTextsWithProgress(ctx context.Context, ai *aiProvider, taskType string, texts []string, onProgress func(string)) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}

	batchSize, pause := embedTuningForProvider(ai)
	out := make([][]float32, 0, len(texts))
	totalBatches := (len(texts) + batchSize - 1) / batchSize

	for start := 0; start < len(texts); start += batchSize {
		end := start + batchSize
		if end > len(texts) {
			end = len(texts)
		}
		batchNum := (start / batchSize) + 1
		if onProgress != nil {
			onProgress(fmt.Sprintf("Embedding batch %d/%d", batchNum, totalBatches))
		}
		if totalBatches > 1 && (batchNum == 1 || batchNum%5 == 0 || batchNum == totalBatches) {
			fmt.Printf("   -> embedding batch %d/%d...\n", batchNum, totalBatches)
		}

		var vectors [][]float32
		var err error
		for attempt := 0; attempt < 8; attempt++ {
			vectors, err = ai.embedBatch(ctx, taskType, texts[start:end])
			if err == nil {
				break
			}
			if !isRetryableError(err) {
				return nil, err
			}
			if attempt < 7 {
				wait := time.Duration(attempt+1) * 3 * time.Second
				if isRateLimitError(err) {
					wait = 65 * time.Second
					if onProgress != nil {
						onProgress(fmt.Sprintf("Batas kuota API di batch %d/%d, menunggu %v", batchNum, totalBatches, wait))
					}
					fmt.Printf("   -> batas kuota/menit API tercapai di batch %d/%d, jeda %v...\n", batchNum, totalBatches, wait)
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(wait):
				}
			}
		}
		if err != nil {
			return nil, err
		}
		out = append(out, vectors...)
		if end < len(texts) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(pause):
			}
		}
	}

	return out, nil
}

func isSupportedDoc(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".pdf", ".docx", ".pptx", ".txt", ".md":
		return true
	default:
		return false
	}
}

func ingestSingleFile(
	ctx context.Context,
	dataDir, path, categoryOverride, topicOverride string,
	force, dryRun bool,
	ai *aiProvider,
	mysql *mysqlStore,
	qdrant *qdrantClient,
	collectionReady *bool,
) (string, int, *DocumentRecord, error) {
	relPath, relErr := filepath.Rel(dataDir, path)
	if relErr != nil {
		relPath = path
	}
	relPath = filepath.ToSlash(relPath)
	filename := filepath.Base(path)

	fileHash, err := computeFileSHA256(path)
	if err != nil {
		return "failed", 0, nil, fmt.Errorf("gagal hitung hash %s: %w", relPath, err)
	}

	if !force && !dryRun {
		_, existingHash, exists, err := mysql.getDocumentByPath(ctx, relPath)
		if err != nil {
			return "failed", 0, nil, fmt.Errorf("gagal cek MySQL %s: %w", relPath, err)
		}
		if exists && existingHash == fileHash {
			return "skipped", 0, nil, nil
		}
	}

	fileType, sections, err := extractDocument(path)
	if err != nil {
		return "failed", 0, nil, fmt.Errorf("gagal ekstrak %s: %w", relPath, err)
	}

	if len(sections) == 0 && !dryRun && (fileType == "pptx" || fileType == "pdf") {
		ocrSections, ocrErr := extractDocumentWithVisionOCR(ctx, path, fileType, ai)
		if ocrErr != nil {
			return "failed", 0, nil, fmt.Errorf("gagal Vision OCR %s: %w", relPath, ocrErr)
		}
		sections = ocrSections
	}

	chunks := chunkSections(sections, chunkMaxRunes, chunkOverlapRunes)
	if len(chunks) == 0 {
		return "empty", len(sections), nil, nil
	}

	category := strings.TrimSpace(categoryOverride)
	if category == "" {
		category = inferCategory(relPath)
	}
	topic := strings.TrimSpace(topicOverride)
	if topic == "" || topic == "auto" {
		topic = inferTopic(filename)
	}

	doc := DocumentRecord{
		Filename: filename,
		Filepath: relPath,
		FileType: fileType,
		Category: category,
		Topic:    topic,
		FileHash: fileHash,
	}

	if dryRun {
		return "processed", len(chunks), &doc, nil
	}

	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Content
	}

	updateTrainingProgress(filename, fmt.Sprintf("Memproses %d potongan teks...", len(chunks)), "")
	vectors, err := embedTextsWithProgress(ctx, ai, "RETRIEVAL_DOCUMENT", texts, func(prog string) {
		updateTrainingProgress(filename, prog, "")
	})
	if err != nil {
		return "failed", 0, nil, fmt.Errorf("gagal embedding %s: %w", relPath, err)
	}

	updateTrainingProgress(filename, "Menyimpan ke MySQL & Qdrant...", "")

	if collectionReady == nil || !*collectionReady {
		if err := qdrant.ensureCollection(ctx, len(vectors[0]), force); err != nil {
			return "failed", 0, nil, err
		}
		if collectionReady != nil {
			*collectionReady = true
		}
	}

	storedChunks, oldChunkIDs, err := mysql.saveDocumentChunks(ctx, doc, chunks)
	if err != nil {
		return "failed", 0, nil, fmt.Errorf("gagal simpan ke MySQL %s: %w", relPath, err)
	}
	if len(storedChunks) > 0 {
		doc.ID = storedChunks[0].DocumentID
	}

	if len(oldChunkIDs) > 0 {
		if err := qdrant.deletePoints(ctx, oldChunkIDs); err != nil {
			log.Printf("PERINGATAN: gagal menghapus point lama di Qdrant untuk %s: %v", relPath, err)
		}
	}

	points := make([]qdrantPoint, len(storedChunks))
	for i, sc := range storedChunks {
		points[i] = qdrantPoint{
			ID:     sc.ID,
			Vector: vectors[i],
			Payload: map[string]any{
				"document_id":     sc.DocumentID,
				"filename":        doc.Filename,
				"category":        doc.Category,
				"topic":           doc.Topic,
				"page_or_section": sc.PageOrSection,
			},
		}
	}

	if err := qdrant.upsertPoints(ctx, points); err != nil {
		return "failed", 0, nil, fmt.Errorf("gagal simpan vektor ke Qdrant %s: %w", relPath, err)
	}

	return "processed", len(chunks), &doc, nil
}

func runIngest(ctx context.Context, dataDir, filter string, force, dryRun bool, ai *aiProvider, mysql *mysqlStore, qdrant *qdrantClient) (ingestSummary, error) {
	ingestMu.Lock()
	defer ingestMu.Unlock()

	var summary ingestSummary
	if !dryRun {
		if ai == nil {
			return summary, fmt.Errorf("provider AI belum diinisialisasi")
		}
		if errMsg := ai.embedReadyError(); errMsg != "" {
			return summary, fmt.Errorf("%s", errMsg)
		}
		if mysql == nil || qdrant == nil {
			return summary, fmt.Errorf("MySQL atau Qdrant belum terhubung")
		}
	}

	collectionReady := false

	var files []string
	err := filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if isSupportedDoc(path) {
			if filter != "" && !strings.Contains(strings.ToLower(path), strings.ToLower(filter)) {
				return nil
			}
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return summary, fmt.Errorf("gagal membaca folder %s: %w", dataDir, err)
	}

	sort.Strings(files)
	if len(files) == 0 {
		fmt.Printf("Tidak ada dokumen (.pdf/.docx/.pptx/.txt/.md) di folder %s.\n", dataDir)
		return summary, nil
	}

	fmt.Printf("Ditemukan %d file di %s. Memulai proses ingestion ke MySQL + Qdrant...\n", len(files), dataDir)

	for idx, path := range files {
		relPath, relErr := filepath.Rel(dataDir, path)
		if relErr != nil {
			relPath = path
		}
		relPath = filepath.ToSlash(relPath)
		if !dryRun {
			updateTrainingProgress(relPath, fmt.Sprintf("Memeriksa file %d/%d", idx+1, len(files)), "")
		}

		status, count, doc, err := ingestSingleFile(ctx, dataDir, path, "", "", force, dryRun, ai, mysql, qdrant, &collectionReady)
		if err != nil {
			log.Printf("[%d/%d] GAGAL %v", idx+1, len(files), err)
			summary.Failed++
			continue
		}

		switch status {
		case "skipped":
			fmt.Printf("[%d/%d] Dilewati (sudah terindeks): %s\n", idx+1, len(files), relPath)
			summary.Skipped++
		case "empty":
			if dryRun {
				fmt.Printf("[%d/%d] INFO (dry-run): %s tidak berisi teks polos (saat -ingest akan dibaca memakai Vision OCR).\n", idx+1, len(files), relPath)
			} else {
				log.Printf("[%d/%d] PERINGATAN: %s tidak menghasilkan teks, dilewati.", idx+1, len(files), relPath)
			}
			summary.Skipped++
		case "processed":
			if dryRun && doc != nil {
				fmt.Printf("[%d/%d] OK (dry-run): %s -> %d potongan (%s/%s)\n",
					idx+1, len(files), relPath, count, doc.Category, doc.Topic)
			} else {
				fmt.Printf("[%d/%d] Berhasil: %s (%d potongan tersimpan).\n", idx+1, len(files), relPath, count)
			}
			summary.Processed++
		}
	}

	fmt.Printf("Selesai ingestion: %d diproses, %d dilewati, %d gagal.\n", summary.Processed, summary.Skipped, summary.Failed)
	if summary.Failed > 0 && summary.Processed == 0 {
		return summary, fmt.Errorf("semua dokumen baru gagal diproses")
	}
	return summary, nil
}
