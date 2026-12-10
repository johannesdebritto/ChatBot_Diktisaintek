package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSumopodChatAndEmbedding(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test-sumopod" {
			t.Fatalf("unexpected Authorization header: %q", got)
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			var req struct {
				Model    string `json:"model"`
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode chat req: %v", err)
			}
			if req.Model != "gpt-4o-mini" || len(req.Messages) != 2 {
				t.Fatalf("unexpected chat payload: %+v", req)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]string{"content": "Jawaban sesuai PMK."}},
				},
			})
		case "/v1/embeddings":
			var req struct {
				Model      string   `json:"model"`
				Input      []string `json:"input"`
				Dimensions int      `json:"dimensions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode embed req: %v", err)
			}
			if req.Model != "text-embedding-3-small" || req.Dimensions != defaultVectorDim || len(req.Input) != 2 {
				t.Fatalf("unexpected embed payload: %+v", req)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"index": 1, "embedding": []float32{0.4, 0.5}},
					{"index": 0, "embedding": []float32{0.1, 0.2}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	})

	p := &aiProvider{
		chatProvider:    "sumopod",
		embedProvider:   "sumopod",
		sumopodBaseURL:  "https://mock.sumopod.local/v1",
		sumopodAPIKey:   "sk-test-sumopod",
		sumopodModel:    "gpt-4o-mini",
		sumopodEmbModel: "text-embedding-3-small",
		httpClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				return rec.Result(), nil
			}),
		},
	}

	reply, err := p.generateReply(context.Background(), "system rule", "apa itu BMN?")
	if err != nil {
		t.Fatalf("generateReply error: %v", err)
	}
	if reply != "Jawaban sesuai PMK." {
		t.Fatalf("unexpected reply: %q", reply)
	}

	vecs, err := p.embedBatch(context.Background(), "RETRIEVAL_QUERY", []string{"pertama", "kedua"})
	if err != nil {
		t.Fatalf("embedBatch error: %v", err)
	}
	if len(vecs) != 2 || vecs[0][0] != 0.1 || vecs[1][0] != 0.4 {
		t.Fatalf("unexpected ordered vectors: %+v", vecs)
	}
}

func TestSumopodGPT5NanoOmitsTemperatureAndSupportsVision(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		if _, hasTemp := raw["temperature"]; hasTemp {
			t.Fatalf("gpt-5-nano should omit temperature, got: %v", raw["temperature"])
		}
		if raw["model"] != "gpt-5-nano" {
			t.Fatalf("unexpected model: %v", raw["model"])
		}

		msgs := raw["messages"].([]any)
		first := msgs[0].(map[string]any)
		if contentArr, ok := first["content"].([]any); ok {
			if len(contentArr) != 2 {
				t.Fatalf("expected text + image_url parts, got %d", len(contentArr))
			}
			imgPart := contentArr[1].(map[string]any)
			imgURL := imgPart["image_url"].(map[string]any)["url"].(string)
			if !strings.HasPrefix(imgURL, "data:image/png;base64,") {
				t.Fatalf("unexpected image data url: %q", imgURL)
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": "Panduan Laporan Keuangan Satker"}},
			},
		})
	})

	p := &aiProvider{
		chatProvider:       "sumopod",
		sumopodBaseURL:     "https://mock.sumopod.local/v1",
		sumopodAPIKey:      "sk-test",
		sumopodModel:       "gpt-5-nano",
		sumopodVisionModel: "gpt-5-nano",
		httpClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				return rec.Result(), nil
			}),
		},
	}

	reply, err := p.generateReply(context.Background(), "system", "halo")
	if err != nil || reply != "Panduan Laporan Keuangan Satker" {
		t.Fatalf("generateReply failed: reply=%q err=%v", reply, err)
	}

	ocrText, err := p.extractTextFromImage(context.Background(), "image/png", bytes.Repeat([]byte{0x89, 0x50, 0x4E, 0x47}, 600))
	if err != nil || ocrText != "Panduan Laporan Keuangan Satker" {
		t.Fatalf("extractTextFromImage failed: text=%q err=%v", ocrText, err)
	}
}

func TestExtractPPTXImages(t *testing.T) {
	dir := t.TempDir()
	pptxPath := filepath.Join(dir, "slides_img.pptx")
	imgData := string(bytes.Repeat([]byte{0xFF}, 2500))

	createZipFile(t, pptxPath, map[string]string{
		"ppt/slides/slide1.xml":           `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"></p:sld>`,
		"ppt/slides/_rels/slide1.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="../media/slide1.png"/></Relationships>`,
		"ppt/media/slide1.png":            imgData,
	})

	items, err := extractPPTXImages(pptxPath)
	if err != nil {
		t.Fatalf("extractPPTXImages error: %v", err)
	}
	if len(items) != 1 || items[0].Label != "Slide 1" || items[0].MimeType != "image/png" || len(items[0].Data) != 2500 {
		t.Fatalf("unexpected slide image items: %+v", items)
	}
}
