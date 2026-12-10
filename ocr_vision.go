package main

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

type slideImageItem struct {
	Label    string
	MimeType string
	Data     []byte
}

func imageMimeFromExt(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	default:
		return ""
	}
}

func extractPPTXImages(pptxPath string) ([]slideImageItem, error) {
	zr, err := zip.OpenReader(pptxPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	zipByName := make(map[string]*zip.File, len(zr.File))
	type slideRef struct {
		num int
	}
	var slides []slideRef

	for _, f := range zr.File {
		zipByName[f.Name] = f
		if strings.HasPrefix(f.Name, "ppt/slides/slide") && strings.HasSuffix(f.Name, ".xml") {
			matches := slideNumRegex.FindStringSubmatch(f.Name)
			if len(matches) != 2 {
				continue
			}
			num, convErr := strconv.Atoi(matches[1])
			if convErr != nil {
				continue
			}
			slides = append(slides, slideRef{num: num})
		}
	}

	sort.Slice(slides, func(i, j int) bool {
		return slides[i].num < slides[j].num
	})

	type relXML struct {
		Relationships []struct {
			Type   string `xml:"Type,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}

	var items []slideImageItem
	for _, s := range slides {
		relsName := fmt.Sprintf("ppt/slides/_rels/slide%d.xml.rels", s.num)
		rf, ok := zipByName[relsName]
		if !ok {
			continue
		}

		rc, err := rf.Open()
		if err != nil {
			continue
		}
		var rels relXML
		decErr := xml.NewDecoder(rc).Decode(&rels)
		rc.Close()
		if decErr != nil {
			continue
		}

		for _, r := range rels.Relationships {
			if !strings.HasSuffix(strings.ToLower(r.Type), "/image") {
				continue
			}
			target := strings.TrimPrefix(path.Clean("ppt/slides/"+strings.ReplaceAll(r.Target, "\\", "/")), "/")
			imgFile, ok := zipByName[target]
			if !ok {
				continue
			}
			mime := imageMimeFromExt(target)
			if mime == "" {
				continue
			}
			irc, err := imgFile.Open()
			if err != nil {
				continue
			}
			data, readErr := io.ReadAll(irc)
			irc.Close()
			if readErr != nil || len(data) < 2048 {
				continue
			}
			items = append(items, slideImageItem{
				Label:    fmt.Sprintf("Slide %d", s.num),
				MimeType: mime,
				Data:     data,
			})
		}
	}

	return items, nil
}

const winPDFRenderScript = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$asTask = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object { $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`1" + `' })[0]
$asTaskAction = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object { $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncAction' })[0]
function Await($op, $type) { $m = $asTask.MakeGenericMethod($type); $t = $m.Invoke($null, @($op)); $t.Wait(); return $t.Result }
function AwaitAction($op) { $t = $asTaskAction.Invoke($null, @($op)); $t.Wait() }
[Windows.Data.Pdf.PdfDocument, Windows.Data.Pdf, ContentType=WindowsRuntime] | Out-Null
[Windows.Storage.Streams.InMemoryRandomAccessStream, Windows.Storage.Streams, ContentType=WindowsRuntime] | Out-Null

$pdfPath = $env:CHATBOT_PDF_PATH
$outDir = $env:CHATBOT_PNG_DIR
$fs = [System.IO.File]::OpenRead($pdfPath)
try {
    $ras = [System.IO.WindowsRuntimeStreamExtensions]::AsRandomAccessStream($fs)
    $doc = Await ([Windows.Data.Pdf.PdfDocument]::LoadFromStreamAsync($ras)) ([Windows.Data.Pdf.PdfDocument])
    for ($i = 0; $i -lt $doc.PageCount; $i++) {
        $page = $doc.GetPage($i)
        try {
            $stream = [Windows.Storage.Streams.InMemoryRandomAccessStream]::new()
            try {
                AwaitAction ($page.RenderToStreamAsync($stream))
                $stream.Seek(0)
                $netStream = [System.IO.WindowsRuntimeStreamExtensions]::AsStreamForRead($stream)
                $outFile = Join-Path $outDir ("page_{0:D4}.png" -f ($i + 1))
                $outFs = [System.IO.File]::Create($outFile)
                try {
                    $netStream.CopyTo($outFs)
                } finally {
                    $outFs.Dispose()
                }
            } finally {
                $stream.Dispose()
            }
        } finally {
            $page.Dispose()
        }
    }
} finally {
    $fs.Dispose()
}
`

func renderPDFPagesToPNG(ctx context.Context, pdfPath, outDir string) ([]string, error) {
	if runtime.GOOS != "windows" {
		return nil, fmt.Errorf("render PDF otomatis hanya didukung di Windows")
	}

	absPDF, err := filepath.Abs(pdfPath)
	if err != nil {
		absPDF = pdfPath
	}

	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", winPDFRenderScript)
	cmd.Env = append(os.Environ(),
		"CHATBOT_PDF_PATH="+absPDF,
		"CHATBOT_PNG_DIR="+outDir,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("gagal render PDF ke gambar: %w (%s)", err, strings.TrimSpace(string(output)))
	}

	matches, err := filepath.Glob(filepath.Join(outDir, "page_*.png"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	return matches, nil
}

func ocrImageWithRetry(ctx context.Context, ai *aiProvider, mimeType string, imgBytes []byte) (string, error) {
	var text string
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		text, err = ai.extractTextFromImage(ctx, mimeType, imgBytes)
		if err == nil {
			return text, nil
		}
		if !isRetryableError(err) {
			return "", err
		}
		if attempt < 4 {
			wait := time.Duration(attempt+1) * 3 * time.Second
			if isRateLimitError(err) {
				wait = 65 * time.Second
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(wait):
			}
		}
	}
	return "", err
}

func extractDocumentWithVisionOCR(ctx context.Context, docPath, fileType string, ai *aiProvider) ([]ExtractedSection, error) {
	if ai == nil || ai.chatReadyError() != "" {
		return nil, nil
	}

	var items []slideImageItem
	switch fileType {
	case "pptx":
		var err error
		items, err = extractPPTXImages(docPath)
		if err != nil {
			return nil, err
		}
	case "pdf":
		tmpDir, err := os.MkdirTemp("", "chatbot-pdf-ocr-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmpDir)

		pngPaths, err := renderPDFPagesToPNG(ctx, docPath, tmpDir)
		if err != nil {
			return nil, err
		}
		for i, p := range pngPaths {
			data, readErr := os.ReadFile(p)
			if readErr != nil {
				continue
			}
			items = append(items, slideImageItem{
				Label:    fmt.Sprintf("Hal. %d", i+1),
				MimeType: "image/png",
				Data:     data,
			})
		}
	default:
		return nil, nil
	}

	if len(items) == 0 {
		return nil, nil
	}

	fmt.Printf("   -> teks kosong, menjalankan Vision OCR pada %d gambar...\n", len(items))
	var sections []ExtractedSection
	for i, item := range items {
		fmt.Printf("   -> OCR Vision %d/%d (%s)...\n", i+1, len(items), item.Label)
		text, err := ocrImageWithRetry(ctx, ai, item.MimeType, item.Data)
		if err != nil {
			log.Printf("   -> PERINGATAN OCR %s (%s): %v", docPath, item.Label, err)
			if !isRetryableError(err) {
				return sections, err
			}
			continue
		}
		if text == "" {
			continue
		}
		sections = append(sections, ExtractedSection{
			PageOrSection: item.Label,
			Text:          text,
		})
	}
	return sections, nil
}
