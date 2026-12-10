package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type qdrantClient struct {
	baseURL    string
	collection string
	httpClient *http.Client
}

type qdrantPoint struct {
	ID      uint64         `json:"id"`
	Vector  []float32      `json:"vector"`
	Payload map[string]any `json:"payload,omitempty"`
}

type qdrantSearchHit struct {
	ID    uint64  `json:"id"`
	Score float64 `json:"score"`
}

func newQdrantClientFromEnv() *qdrantClient {
	host := envOrDefault("QDRANT_HOST", "localhost")
	port := envOrDefault("QDRANT_PORT", "6333")
	collection := envOrDefault("QDRANT_COLLECTION", "chatbot_rag_chunks")

	return &qdrantClient{
		baseURL:    fmt.Sprintf("http://%s:%s", host, port),
		collection: collection,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
}

func (q *qdrantClient) doJSON(ctx context.Context, method, path string, body any, out any) (int, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, q.baseURL+path, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := q.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return resp.StatusCode, respBytes, err
		}
	}
	return resp.StatusCode, respBytes, nil
}

func (q *qdrantClient) ping(ctx context.Context) error {
	status, raw, err := q.doJSON(ctx, http.MethodGet, "/collections", nil, nil)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("qdrant status %d: %s", status, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (q *qdrantClient) ensureCollection(ctx context.Context, vectorSize int, recreateIfMismatch bool) error {
	path := "/collections/" + q.collection
	var info struct {
		Result struct {
			Config struct {
				Params struct {
					Vectors struct {
						Size int `json:"size"`
					} `json:"vectors"`
				} `json:"params"`
			} `json:"config"`
		} `json:"result"`
	}
	status, raw, err := q.doJSON(ctx, http.MethodGet, path, nil, &info)
	if err != nil {
		return err
	}
	if status >= 200 && status < 300 {
		existingSize := info.Result.Config.Params.Vectors.Size
		if existingSize > 0 && existingSize != vectorSize {
			if !recreateIfMismatch {
				return fmt.Errorf("ukuran vektor collection Qdrant (%d) berbeda dengan embedding (%d); jalankan ulang dengan '-ingest -force' untuk membangun ulang indeks", existingSize, vectorSize)
			}
			delStatus, delRaw, delErr := q.doJSON(ctx, http.MethodDelete, path, nil, nil)
			if delErr != nil {
				return delErr
			}
			if delStatus < 200 || delStatus >= 300 {
				return fmt.Errorf("gagal menghapus collection lama Qdrant (%d): %s", delStatus, strings.TrimSpace(string(delRaw)))
			}
		} else {
			return nil
		}
	} else if status != http.StatusNotFound {
		return fmt.Errorf("gagal mengecek collection Qdrant (%d): %s", status, strings.TrimSpace(string(raw)))
	}

	payload := map[string]any{
		"vectors": map[string]any{
			"size":     vectorSize,
			"distance": "Cosine",
		},
	}
	putStatus, putRaw, err := q.doJSON(ctx, http.MethodPut, path, payload, nil)
	if err != nil {
		return err
	}
	if putStatus < 200 || putStatus >= 300 {
		return fmt.Errorf("gagal membuat collection Qdrant (%d): %s", putStatus, strings.TrimSpace(string(putRaw)))
	}
	return nil
}

func (q *qdrantClient) deletePoints(ctx context.Context, ids []uint64) error {
	if len(ids) == 0 {
		return nil
	}
	path := fmt.Sprintf("/collections/%s/points/delete?wait=true", q.collection)
	payload := map[string]any{"points": ids}
	status, raw, err := q.doJSON(ctx, http.MethodPost, path, payload, nil)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("gagal menghapus point Qdrant (%d): %s", status, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (q *qdrantClient) upsertPoints(ctx context.Context, points []qdrantPoint) error {
	if len(points) == 0 {
		return nil
	}
	path := fmt.Sprintf("/collections/%s/points?wait=true", q.collection)
	const batchSize = 64
	for start := 0; start < len(points); start += batchSize {
		end := start + batchSize
		if end > len(points) {
			end = len(points)
		}
		payload := map[string]any{
			"points": points[start:end],
		}
		status, raw, err := q.doJSON(ctx, http.MethodPut, path, payload, nil)
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("gagal upsert point Qdrant (%d): %s", status, strings.TrimSpace(string(raw)))
		}
	}
	return nil
}

func (q *qdrantClient) search(ctx context.Context, vector []float32, limit int) ([]qdrantSearchHit, error) {
	path := fmt.Sprintf("/collections/%s/points/search", q.collection)
	payload := map[string]any{
		"vector":       vector,
		"limit":        limit,
		"with_payload": false,
	}

	var resp struct {
		Result []qdrantSearchHit `json:"result"`
	}
	status, raw, err := q.doJSON(ctx, http.MethodPost, path, payload, &resp)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("gagal search Qdrant (%d): %s", status, strings.TrimSpace(string(raw)))
	}
	return resp.Result, nil
}
