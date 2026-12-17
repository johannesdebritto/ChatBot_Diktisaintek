package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
)

// ExtractedSection holds text extracted from a logical unit (PDF page, PPTX slide, or DOCX body).
type ExtractedSection struct {
	PageOrSection string
	Text          string
}

// TextChunk represents a normalized, bounded piece of text ready for storage and embedding.
type TextChunk struct {
	ChunkIndex    int
	PageOrSection string
	Content       string
}

var (
	multiSpaceRegex = regexp.MustCompile(`[ \t]+`)
	multiNLRegex    = regexp.MustCompile(`\n{3,}`)
	slideNumRegex   = regexp.MustCompile(`slide(\d+)\.xml$`)
)

func computeFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func inferCategory(relPath string) string {
	lower := strings.ToLower(filepath.ToSlash(relPath))
	switch {
	case strings.Contains(lower, "peraturan/"):
		return "peraturan"
	case strings.Contains(lower, "pedoman/"):
		return "pedoman"
	case strings.Contains(lower, "panduan/"):
		return "panduan"
	case strings.Contains(lower, "qna/"):
		return "qna"
	default:
		return "umum"
	}
}

func inferTopic(filename string) string {
	lower := strings.ToLower(filename)
	switch {
	case strings.Contains(lower, "perencanaan"):
		return "perencanaan"
	case strings.Contains(lower, "pelaksanaan"):
		return "pelaksanaan"
	case strings.Contains(lower, "pelaporan") || strings.Contains(lower, "laporan_keuangan") || strings.Contains(lower, "laporan keuangan") || strings.Contains(lower, "akuntansi"):
		return "pelaporan"
	default:
		return "umum"
	}
}

func extractDocument(path string) (string, []ExtractedSection, error) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".pdf":
		sections, err := extractPDF(path)
		return "pdf", sections, err
	case ".docx":
		sections, err := extractDOCX(path)
		return "docx", sections, err
	case ".pptx":
		sections, err := extractPPTX(path)
		return "pptx", sections, err
	case ".txt", ".md":
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", nil, err
		}
		text := normalizeText(string(raw))
		if text == "" {
			return strings.TrimPrefix(ext, "."), nil, nil
		}
		return strings.TrimPrefix(ext, "."), []ExtractedSection{{PageOrSection: "Dokumen", Text: text}}, nil
	default:
		return "", nil, fmt.Errorf("format file tidak didukung: %s", ext)
	}
}

func extractPDF(path string) (sections []ExtractedSection, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic saat membaca PDF %s: %v", path, r)
		}
	}()

	f, r, err := pdf.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	numPages := r.NumPage()
	for i := 1; i <= numPages; i++ {
		text, pageErr := extractPDFPageSafe(r, i)
		if pageErr != nil {
			continue
		}
		text = normalizeText(text)
		if text == "" {
			continue
		}
		sections = append(sections, ExtractedSection{
			PageOrSection: fmt.Sprintf("Hal. %d", i),
			Text:          text,
		})
	}
	return sections, nil
}

func extractPDFPageSafe(r *pdf.Reader, pageNum int) (text string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("gagal membaca halaman %d: %v", pageNum, rec)
		}
	}()
	p := r.Page(pageNum)
	if p.V.IsNull() {
		return "", nil
	}
	return p.GetPlainText(nil)
}

func extractDOCX(path string) ([]ExtractedSection, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			text, parseErr := extractOOXMLText(rc)
			rc.Close()
			if parseErr != nil {
				return nil, parseErr
			}
			text = normalizeText(text)
			if text == "" {
				return nil, nil
			}
			return []ExtractedSection{
				{
					PageOrSection: "Dokumen",
					Text:          text,
				},
			}, nil
		}
	}
	return nil, fmt.Errorf("word/document.xml tidak ditemukan di %s", path)
}

func extractOOXMLText(r io.Reader) (string, error) {
	decoder := xml.NewDecoder(r)
	var sb strings.Builder
	var inText bool

	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "t", "delText":
				inText = true
			case "tab":
				sb.WriteString(" ")
			case "br":
				sb.WriteString("\n")
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t", "delText":
				inText = false
			case "p", "tr":
				sb.WriteString("\n")
			case "tc":
				sb.WriteString(" | ")
			}
		case xml.CharData:
			if inText {
				sb.Write(el)
			}
		}
	}
	return sb.String(), nil
}

func extractPPTX(path string) ([]ExtractedSection, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	type slideFile struct {
		num  int
		file *zip.File
	}
	var slides []slideFile

	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "ppt/slides/slide") && strings.HasSuffix(f.Name, ".xml") {
			matches := slideNumRegex.FindStringSubmatch(f.Name)
			if len(matches) != 2 {
				continue
			}
			num, convErr := strconv.Atoi(matches[1])
			if convErr != nil {
				continue
			}
			slides = append(slides, slideFile{num: num, file: f})
		}
	}

	sort.Slice(slides, func(i, j int) bool {
		return slides[i].num < slides[j].num
	})

	var sections []ExtractedSection
	for _, s := range slides {
		rc, err := s.file.Open()
		if err != nil {
			continue
		}
		text, parseErr := extractOOXMLText(rc)
		rc.Close()
		if parseErr != nil {
			continue
		}
		text = normalizeText(text)
		if text == "" {
			continue
		}
		sections = append(sections, ExtractedSection{
			PageOrSection: fmt.Sprintf("Slide %d", s.num),
			Text:          text,
		})
	}
	return sections, nil
}

func normalizeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = multiSpaceRegex.ReplaceAllString(strings.TrimSpace(line), " ")
		cleaned = append(cleaned, line)
	}
	joined := strings.Join(cleaned, "\n")
	joined = multiNLRegex.ReplaceAllString(joined, "\n\n")
	return strings.TrimSpace(joined)
}

func chunkSections(sections []ExtractedSection, maxRunes, overlapRunes int) []TextChunk {
	if maxRunes <= 0 {
		maxRunes = 1200
	}
	if overlapRunes < 0 || overlapRunes >= maxRunes {
		overlapRunes = 200
	}

	var chunks []TextChunk
	chunkIdx := 0

	for _, sec := range sections {
		runes := []rune(strings.TrimSpace(sec.Text))
		if len(runes) == 0 {
			continue
		}

		start := 0
		for start < len(runes) {
			end := start + maxRunes
			if end >= len(runes) {
				end = len(runes)
			} else {
				// Mundurkan batas akhir ke pemisah paragraf/baris/spasi agar tidak memotong kata.
				searchStart := start + (maxRunes * 2 / 3)
				best := -1
				for i := end; i > searchStart; i-- {
					if runes[i-1] == '\n' {
						best = i
						break
					}
					if best == -1 && unicode.IsSpace(runes[i-1]) {
						best = i
					}
				}
				if best != -1 {
					end = best
				}
			}

			piece := strings.TrimSpace(string(runes[start:end]))
			if utf8.RuneCountInString(piece) >= 20 {
				chunks = append(chunks, TextChunk{
					ChunkIndex:    chunkIdx,
					PageOrSection: sec.PageOrSection,
					Content:       piece,
				})
				chunkIdx++
			}

			if end >= len(runes) {
				break
			}

			nextStart := end - overlapRunes
			if nextStart <= start {
				nextStart = end
			}
			// Majukan nextStart ke awal kata jika mendarat di tengah kata.
			for nextStart < end && nextStart > 0 && !unicode.IsSpace(runes[nextStart-1]) && !unicode.IsSpace(runes[nextStart]) {
				nextStart++
			}
			start = nextStart
		}
	}

	return chunks
}
