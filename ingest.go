package main

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultEmbeddingModel = "gemini-embedding-001"
	defaultVectorDim      = 768
	embedBatchSize        = 20
	chunkMaxRunes         = 1200
	chunkOverlapRunes     = 200
)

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
	if len(texts) == 0 {
		return nil, nil
	}

	out := make([][]float32, 0, len(texts))
	totalBatches := (len(texts) + embedBatchSize - 1) / embedBatchSize

	for start := 0; start < len(texts); start += embedBatchSize {
		end := start + embedBatchSize
		if end > len(texts) {
			end = len(texts)
		}
		batchNum := (start / embedBatchSize) + 1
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
			case <-time.After(1500 * time.Millisecond):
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

func runIngest(ctx context.Context, dataDir, filter string, force, dryRun bool, ai *aiProvider, mysql *mysqlStore, qdrant *qdrantClient) error {
	if !dryRun {
		if ai == nil {
			return fmt.Errorf("provider AI belum diinisialisasi")
		}
		if errMsg := ai.embedReadyError(); errMsg != "" {
			return fmt.Errorf("%s", errMsg)
		}
		if mysql == nil || qdrant == nil {
			return fmt.Errorf("MySQL atau Qdrant belum terhubung")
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
		return fmt.Errorf("gagal membaca folder %s: %w", dataDir, err)
	}

	sort.Strings(files)
	if len(files) == 0 {
		fmt.Printf("Tidak ada dokumen (.pdf/.docx/.pptx/.txt/.md) di folder %s.\n", dataDir)
		return nil
	}

	fmt.Printf("Ditemukan %d file di %s. Memulai proses ingestion ke MySQL + Qdrant...\n", len(files), dataDir)

	var processed, skipped, failed int
	for idx, path := range files {
		relPath, relErr := filepath.Rel(dataDir, path)
		if relErr != nil {
			relPath = path
		}
		relPath = filepath.ToSlash(relPath)
		filename := filepath.Base(path)

		fileHash, err := computeFileSHA256(path)
		if err != nil {
			log.Printf("[%d/%d] GAGAL hitung hash %s: %v", idx+1, len(files), relPath, err)
			failed++
			continue
		}

		if !force && !dryRun {
			_, existingHash, exists, err := mysql.getDocumentByPath(ctx, relPath)
			if err != nil {
				log.Printf("[%d/%d] GAGAL cek MySQL %s: %v", idx+1, len(files), relPath, err)
				failed++
				continue
			}
			if exists && existingHash == fileHash {
				fmt.Printf("[%d/%d] Dilewati (sudah terindeks): %s\n", idx+1, len(files), relPath)
				skipped++
				continue
			}
		}

		fileType, sections, err := extractDocument(path)
		if err != nil {
			log.Printf("[%d/%d] GAGAL ekstrak %s: %v", idx+1, len(files), relPath, err)
			failed++
			continue
		}

		if len(sections) == 0 && !dryRun && (fileType == "pptx" || fileType == "pdf") {
			ocrSections, ocrErr := extractDocumentWithVisionOCR(ctx, path, fileType, ai)
			if ocrErr != nil {
				log.Printf("[%d/%d] GAGAL Vision OCR %s: %v", idx+1, len(files), relPath, ocrErr)
				failed++
				continue
			}
			sections = ocrSections
		}

		chunks := chunkSections(sections, chunkMaxRunes, chunkOverlapRunes)
		if len(chunks) == 0 {
			if dryRun && (fileType == "pptx" || fileType == "pdf") {
				fmt.Printf("[%d/%d] INFO (dry-run): %s tidak berisi teks polos (saat -ingest akan dibaca memakai Vision OCR).\n", idx+1, len(files), relPath)
			} else {
				log.Printf("[%d/%d] PERINGATAN: %s tidak menghasilkan teks, dilewati.", idx+1, len(files), relPath)
			}
			skipped++
			continue
		}

		if dryRun {
			fmt.Printf("[%d/%d] OK (dry-run): %s -> %d bagian, %d potongan (%s/%s)\n",
				idx+1, len(files), relPath, len(sections), len(chunks), inferCategory(relPath), inferTopic(filename))
			processed++
			continue
		}

		texts := make([]string, len(chunks))
		for i, c := range chunks {
			texts[i] = c.Content
		}

		fmt.Printf("[%d/%d] Memproses %s (%d potongan)...\n", idx+1, len(files), relPath, len(chunks))
		vectors, err := embedTexts(ctx, ai, "RETRIEVAL_DOCUMENT", texts)
		if err != nil {
			log.Printf("[%d/%d] GAGAL embedding %s: %v", idx+1, len(files), relPath, err)
			failed++
			continue
		}

		if !collectionReady {
			if err := qdrant.ensureCollection(ctx, len(vectors[0]), force); err != nil {
				return err
			}
			collectionReady = true
		}

		doc := DocumentRecord{
			Filename: filename,
			Filepath: relPath,
			FileType: fileType,
			Category: inferCategory(relPath),
			Topic:    inferTopic(filename),
			FileHash: fileHash,
		}

		storedChunks, oldChunkIDs, err := mysql.saveDocumentChunks(ctx, doc, chunks)
		if err != nil {
			log.Printf("[%d/%d] GAGAL simpan ke MySQL %s: %v", idx+1, len(files), relPath, err)
			failed++
			continue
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
			log.Printf("[%d/%d] GAGAL simpan vektor ke Qdrant %s: %v", idx+1, len(files), relPath, err)
			failed++
			continue
		}

		processed++
	}

	fmt.Printf("Selesai ingestion: %d diproses, %d dilewati, %d gagal.\n", processed, skipped, failed)
	if failed > 0 && processed == 0 {
		return fmt.Errorf("semua dokumen baru gagal diproses")
	}
	return nil
}
