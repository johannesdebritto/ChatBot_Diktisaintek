package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"google.golang.org/genai"
)

const (
	defaultSumopodBaseURL  = "https://ai.sumopod.com/v1"
	defaultSumopodModel    = "gpt-5-nano"
	defaultSumopodEmbModel = "text-embedding-3-small"
)

type aiProvider struct {
	chatProvider  string
	embedProvider string

	geminiClient   *genai.Client
	geminiModel    string
	geminiEmbModel string

	sumopodBaseURL     string
	sumopodAPIKey      string
	sumopodModel       string
	sumopodVisionModel string
	sumopodEmbModel    string
	httpClient         *http.Client
}

func newAIProviderFromEnv(ctx context.Context) *aiProvider {
	geminiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	sumopodKey := strings.TrimSpace(os.Getenv("SUMOPOD_API_KEY"))

	chatProvider := strings.ToLower(strings.TrimSpace(os.Getenv("LLM_PROVIDER")))
	if chatProvider == "" {
		if sumopodKey != "" || geminiKey == "" {
			chatProvider = "sumopod"
		} else {
			chatProvider = "gemini"
		}
	}

	embedProvider := strings.ToLower(strings.TrimSpace(os.Getenv("EMBEDDING_PROVIDER")))
	if embedProvider == "" {
		if sumopodKey != "" || geminiKey == "" {
			embedProvider = "sumopod"
		} else {
			embedProvider = "gemini"
		}
	}

	var gClient *genai.Client
	if geminiKey != "" {
		c, err := genai.NewClient(ctx, &genai.ClientConfig{
			APIKey:  geminiKey,
			Backend: genai.BackendGeminiAPI,
		})
		if err != nil {
			log.Printf("PERINGATAN: gagal menginisialisasi Gemini client: %v", err)
		} else {
			gClient = c
		}
	}

	baseURL := strings.TrimRight(envOrDefault("SUMOPOD_BASE_URL", defaultSumopodBaseURL), "/")

	sumopodModel := envOrDefault("SUMOPOD_MODEL", defaultSumopodModel)
	sumopodVisionModel := envOrDefault("SUMOPOD_VISION_MODEL", sumopodModel)

	return &aiProvider{
		chatProvider:       chatProvider,
		embedProvider:      embedProvider,
		geminiClient:       gClient,
		geminiModel:        envOrDefault("GEMINI_MODEL", defaultGeminiModel),
		geminiEmbModel:     envOrDefault("GEMINI_EMBEDDING_MODEL", defaultEmbeddingModel),
		sumopodBaseURL:     baseURL,
		sumopodAPIKey:      sumopodKey,
		sumopodModel:       sumopodModel,
		sumopodVisionModel: sumopodVisionModel,
		sumopodEmbModel:    envOrDefault("SUMOPOD_EMBEDDING_MODEL", defaultSumopodEmbModel),
		httpClient:         &http.Client{Timeout: 60 * time.Second},
	}
}

func (p *aiProvider) activeChatLabel() string {
	if p.chatProvider == "sumopod" {
		return fmt.Sprintf("sumopod (%s)", p.sumopodModel)
	}
	return fmt.Sprintf("gemini (%s)", p.geminiModel)
}

func (p *aiProvider) activeEmbedLabel() string {
	if p.embedProvider == "sumopod" {
		return fmt.Sprintf("sumopod (%s)", p.sumopodEmbModel)
	}
	return fmt.Sprintf("gemini (%s)", p.geminiEmbModel)
}

func (p *aiProvider) chatReadyError() string {
	switch p.chatProvider {
	case "sumopod":
		if p.sumopodAPIKey == "" {
			return "SUMOPOD_API_KEY belum dikonfigurasi pada file .env."
		}
		return ""
	case "gemini":
		if p.geminiClient == nil {
			return "GEMINI_API_KEY belum dikonfigurasi pada file .env atau environment variable."
		}
		return ""
	default:
		return fmt.Sprintf("LLM_PROVIDER tidak dikenal: %q (gunakan 'gemini' atau 'sumopod').", p.chatProvider)
	}
}

func (p *aiProvider) embedReadyError() string {
	switch p.embedProvider {
	case "sumopod":
		if p.sumopodAPIKey == "" {
			return "SUMOPOD_API_KEY belum dikonfigurasi pada file .env."
		}
		return ""
	case "gemini":
		if p.geminiClient == nil {
			return "GEMINI_API_KEY belum dikonfigurasi pada file .env."
		}
		return ""
	default:
		return fmt.Sprintf("EMBEDDING_PROVIDER tidak dikenal: %q (gunakan 'gemini' atau 'sumopod').", p.embedProvider)
	}
}

func (p *aiProvider) generateReply(ctx context.Context, systemInstruction, userPrompt string) (string, error) {
	switch p.chatProvider {
	case "sumopod":
		return p.generateSumopodReply(ctx, systemInstruction, userPrompt)
	case "gemini":
		return p.generateGeminiReply(ctx, systemInstruction, userPrompt)
	default:
		return "", fmt.Errorf("LLM_PROVIDER tidak dikenal: %s", p.chatProvider)
	}
}

func (p *aiProvider) generateGeminiReply(ctx context.Context, systemInstruction, userPrompt string) (string, error) {
	if p.geminiClient == nil {
		return "", fmt.Errorf("Gemini client belum siap")
	}
	temp := float32(0.2)
	cfg := &genai.GenerateContentConfig{
		SystemInstruction: &genai.Content{
			Parts: []*genai.Part{{Text: systemInstruction}},
		},
		Temperature: &temp,
	}
	result, err := p.geminiClient.Models.GenerateContent(ctx, p.geminiModel, genai.Text(userPrompt), cfg)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(result.Text()), nil
}

func supportsCustomTemperature(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return !strings.HasPrefix(m, "gpt-5") &&
		!strings.HasPrefix(m, "gpt-6") &&
		!strings.HasPrefix(m, "o1") &&
		!strings.HasPrefix(m, "o3") &&
		!strings.HasPrefix(m, "o4")
}

func (p *aiProvider) generateSumopodReply(ctx context.Context, systemInstruction, userPrompt string) (string, error) {
	if p.sumopodAPIKey == "" {
		return "", fmt.Errorf("SUMOPOD_API_KEY belum diisi")
	}

	reqBody := map[string]any{
		"model": p.sumopodModel,
		"messages": []map[string]string{
			{"role": "system", "content": systemInstruction},
			{"role": "user", "content": userPrompt},
		},
	}
	if supportsCustomTemperature(p.sumopodModel) {
		reqBody["temperature"] = 0.2
	}

	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}

	if err := p.postSumopodJSON(ctx, "/chat/completions", reqBody, &resp); err != nil {
		return "", err
	}
	if resp.Error != nil && resp.Error.Message != "" {
		return "", fmt.Errorf("sumopod error: %s", resp.Error.Message)
	}
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("sumopod mengembalikan choices kosong")
	}
	return strings.TrimSpace(resp.Choices[0].Message.Content), nil
}

const ocrVisionPrompt = `Salin dan transkripsikan seluruh teks, judul, poin-poin, angka, dan tabel yang terlihat pada gambar dokumen/slide ini secara lengkap dan akurat dalam teks biasa yang rapi. Jangan mengarang informasi yang tidak ada di gambar. Jika gambar hanya hiasan atau tidak mengandung teks sama sekali, balas persis dengan: KOSONG`

func (p *aiProvider) extractTextFromImage(ctx context.Context, mimeType string, imgBytes []byte) (string, error) {
	if len(imgBytes) == 0 {
		return "", nil
	}

	var text string
	var err error
	switch p.chatProvider {
	case "sumopod":
		text, err = p.extractSumopodImageText(ctx, mimeType, imgBytes)
	case "gemini":
		text, err = p.extractGeminiImageText(ctx, mimeType, imgBytes)
	default:
		return "", fmt.Errorf("LLM_PROVIDER tidak dikenal: %s", p.chatProvider)
	}
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(text)
	if strings.EqualFold(trimmed, "KOSONG") {
		return "", nil
	}
	return normalizeText(trimmed), nil
}

func (p *aiProvider) extractGeminiImageText(ctx context.Context, mimeType string, imgBytes []byte) (string, error) {
	if p.geminiClient == nil {
		return "", fmt.Errorf("Gemini client belum siap")
	}
	contents := []*genai.Content{
		{
			Parts: []*genai.Part{
				{Text: ocrVisionPrompt},
				{InlineData: &genai.Blob{Data: imgBytes, MIMEType: mimeType}},
			},
		},
	}
	resp, err := p.geminiClient.Models.GenerateContent(ctx, p.geminiModel, contents, nil)
	if err != nil {
		return "", err
	}
	return resp.Text(), nil
}

func (p *aiProvider) extractSumopodImageText(ctx context.Context, mimeType string, imgBytes []byte) (string, error) {
	if p.sumopodAPIKey == "" {
		return "", fmt.Errorf("SUMOPOD_API_KEY belum diisi")
	}
	dataURL := fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(imgBytes))
	model := p.sumopodVisionModel
	if model == "" {
		model = p.sumopodModel
	}

	reqBody := map[string]any{
		"model": model,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": ocrVisionPrompt},
					{"type": "image_url", "image_url": map[string]string{"url": dataURL}},
				},
			},
		},
	}
	if supportsCustomTemperature(model) {
		reqBody["temperature"] = 0.1
	}

	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}

	if err := p.postSumopodJSON(ctx, "/chat/completions", reqBody, &resp); err != nil {
		return "", err
	}
	if resp.Error != nil && resp.Error.Message != "" {
		return "", fmt.Errorf("sumopod vision error: %s", resp.Error.Message)
	}
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("sumopod vision mengembalikan choices kosong")
	}
	return resp.Choices[0].Message.Content, nil
}

func (p *aiProvider) embedBatch(ctx context.Context, taskType string, texts []string) ([][]float32, error) {
	switch p.embedProvider {
	case "sumopod":
		return p.embedSumopodBatch(ctx, texts)
	case "gemini":
		return p.embedGeminiBatch(ctx, taskType, texts)
	default:
		return nil, fmt.Errorf("EMBEDDING_PROVIDER tidak dikenal: %s", p.embedProvider)
	}
}

func (p *aiProvider) embedGeminiBatch(ctx context.Context, taskType string, texts []string) ([][]float32, error) {
	if p.geminiClient == nil {
		return nil, fmt.Errorf("Gemini client belum siap")
	}
	dim := int32(defaultVectorDim)
	contents := make([]*genai.Content, 0, len(texts))
	for _, t := range texts {
		contents = append(contents, &genai.Content{
			Parts: []*genai.Part{{Text: t}},
		})
	}
	cfg := &genai.EmbedContentConfig{
		TaskType:             taskType,
		OutputDimensionality: &dim,
	}
	resp, err := p.geminiClient.Models.EmbedContent(ctx, p.geminiEmbModel, contents, cfg)
	if err != nil {
		return nil, err
	}
	if len(resp.Embeddings) != len(texts) {
		return nil, fmt.Errorf("jumlah embedding (%d) tidak cocok dengan jumlah input (%d)", len(resp.Embeddings), len(texts))
	}
	out := make([][]float32, 0, len(resp.Embeddings))
	for _, emb := range resp.Embeddings {
		if len(emb.Values) == 0 {
			return nil, fmt.Errorf("Gemini mengembalikan vektor embedding kosong")
		}
		out = append(out, emb.Values)
	}
	return out, nil
}

func (p *aiProvider) embedSumopodBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if p.sumopodAPIKey == "" {
		return nil, fmt.Errorf("SUMOPOD_API_KEY belum diisi")
	}

	reqBody := map[string]any{
		"model":      p.sumopodEmbModel,
		"input":      texts,
		"dimensions": defaultVectorDim,
	}

	var resp struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}

	if err := p.postSumopodJSON(ctx, "/embeddings", reqBody, &resp); err != nil {
		return nil, err
	}
	if resp.Error != nil && resp.Error.Message != "" {
		return nil, fmt.Errorf("sumopod embedding error: %s", resp.Error.Message)
	}
	if len(resp.Data) != len(texts) {
		return nil, fmt.Errorf("jumlah embedding sumopod (%d) tidak cocok dengan input (%d)", len(resp.Data), len(texts))
	}

	out := make([][]float32, len(texts))
	for _, item := range resp.Data {
		if item.Index < 0 || item.Index >= len(texts) || len(item.Embedding) == 0 {
			return nil, fmt.Errorf("embedding sumopod tidak valid pada index %d", item.Index)
		}
		out[item.Index] = item.Embedding
	}
	return out, nil
}

func (p *aiProvider) postSumopodJSON(ctx context.Context, path string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.sumopodBaseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.sumopodAPIKey)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d dari Sumopod: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return err
		}
	}
	return nil
}
