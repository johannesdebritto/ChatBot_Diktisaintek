package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInferCategoryAndTopic(t *testing.T) {
	if got := inferCategory("peraturan/PMK 107 Tahun 2024.pdf"); got != "peraturan" {
		t.Fatalf("expected peraturan, got %q", got)
	}
	if got := inferCategory("pedoman/Buku_2.docx"); got != "pedoman" {
		t.Fatalf("expected pedoman, got %q", got)
	}
	if got := inferCategory("Panduan/Panduan_Teknis_40_Tahun_2025_Transaksi_Resiprokal.pdf"); got != "panduan" {
		t.Fatalf("expected panduan, got %q", got)
	}
	if got := inferCategory("qna/daftar_tanya.txt"); got != "qna" {
		t.Fatalf("expected qna, got %q", got)
	}

	if got := inferTopic("Buku_I_Pedoman_Perencanaan_Anggaran_KL.docx"); got != "perencanaan" {
		t.Fatalf("expected perencanaan, got %q", got)
	}
	if got := inferTopic("Pelaksanaan Anggaran.pptx"); got != "pelaksanaan" {
		t.Fatalf("expected pelaksanaan, got %q", got)
	}
	if got := inferTopic("Buku_3_Pedoman_Akuntansi_dan_Pelaporan_KL_2026.docx"); got != "pelaporan" {
		t.Fatalf("expected pelaporan, got %q", got)
	}
}

func TestChunkSectionsOverlapAndBoundaries(t *testing.T) {
	text := strings.Repeat("Anggaran negara disusun untuk mendukung perencanaan pembangunan nasional. ", 30)
	chunks := chunkSections([]ExtractedSection{
		{PageOrSection: "Hal. 1", Text: text},
	}, 200, 40)

	if len(chunks) < 5 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for i, ch := range chunks {
		if ch.ChunkIndex != i {
			t.Fatalf("expected chunk index %d, got %d", i, ch.ChunkIndex)
		}
		if ch.PageOrSection != "Hal. 1" {
			t.Fatalf("unexpected section label: %q", ch.PageOrSection)
		}
		if len([]rune(ch.Content)) > 200 {
			t.Fatalf("chunk %d exceeded max runes: %d", i, len([]rune(ch.Content)))
		}
	}
}

func TestExtractDOCXAndPPTX(t *testing.T) {
	dir := t.TempDir()

	docxPath := filepath.Join(dir, "sample.docx")
	createZipFile(t, docxPath, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Pedoman Perencanaan Anggaran Satker</w:t></w:r></w:p><w:p><w:r><w:t>Pasal 1 tentang RKA-KL.</w:t></w:r></w:p></w:body></w:document>`,
	})

	ft, secs, err := extractDocument(docxPath)
	if err != nil {
		t.Fatalf("extractDocument docx failed: %v", err)
	}
	if ft != "docx" || len(secs) != 1 {
		t.Fatalf("unexpected docx output: type=%q sections=%d", ft, len(secs))
	}
	if !strings.Contains(secs[0].Text, "Pedoman Perencanaan Anggaran Satker") || !strings.Contains(secs[0].Text, "Pasal 1 tentang RKA-KL.") {
		t.Fatalf("unexpected docx text: %q", secs[0].Text)
	}

	pptxPath := filepath.Join(dir, "sample.pptx")
	createZipFile(t, pptxPath, map[string]string{
		"ppt/slides/slide2.xml": `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Slide Kedua Pelaksanaan</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
		"ppt/slides/slide1.xml": `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Slide Pertama Judul</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
	})

	ft, secs, err = extractDocument(pptxPath)
	if err != nil {
		t.Fatalf("extractDocument pptx failed: %v", err)
	}
	if ft != "pptx" || len(secs) != 2 {
		t.Fatalf("unexpected pptx output: type=%q sections=%d", ft, len(secs))
	}
	if secs[0].PageOrSection != "Slide 1" || !strings.Contains(secs[0].Text, "Slide Pertama Judul") {
		t.Fatalf("expected Slide 1 first, got %+v", secs[0])
	}
	if secs[1].PageOrSection != "Slide 2" || !strings.Contains(secs[1].Text, "Slide Kedua Pelaksanaan") {
		t.Fatalf("expected Slide 2 second, got %+v", secs[1])
	}
}

func createZipFile(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create zip %s: %v", path, err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip %s: %v", path, err)
	}
}
