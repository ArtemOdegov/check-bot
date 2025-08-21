package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
	"github.com/ledongthuc/pdf"
	"github.com/pkoukk/tiktoken-go"
)

const (
	deepSeekURL   = "https://api.deepseek.com/v1/chat/completions"
	serverPort    = ":8080"
	apiTimeout    = 300 * time.Second // Увеличили таймаут для больших файлов
	uploadPath    = "./uploads"
	maxUploadSize = 10 << 20 // 10 MB
	maxTokens     = 3500     // Оставляем место для ответа
)

var (
	apiClient = &http.Client{
		Timeout: apiTimeout,
	}
	cache  sync.Map
	logger = log.New(os.Stdout, "[DEEPSEEK-API] ", log.LstdFlags|log.Lshortfile)
)

func init() {
	if err := initEnvironment(); err != nil {
		logger.Fatalf("Initialization failed: %v", err)
	}
}

func initEnvironment() error {
	if err := godotenv.Load(); err != nil {
		logger.Printf("Note: .env file not found - using system environment variables")
	}

	if err := os.MkdirAll(uploadPath, os.ModePerm); err != nil {
		return fmt.Errorf("failed to create upload directory: %v", err)
	}

	if os.Getenv("DEEPSEEK_API_KEY") == "" {
		logger.Println("Warning: DEEPSEEK_API_KEY environment variable not set")
	}

	return nil
}

type FileProcessor struct{}

func (fp *FileProcessor) ProcessFile(filePath string) (string, error) {
	ext := strings.ToLower(filepath.Ext(filePath))
	logger.Printf("Processing file: %s (type: %s)", filePath, ext)

	switch ext {
	case ".pdf":
		return fp.processPDF(filePath)
	case ".txt":
		return fp.processText(filePath)
	default:
		return "", fmt.Errorf("unsupported file type: %s", ext)
	}
}

func countTokens(text string) (int, error) {
	encoding := "cl100k_base"
	enc, err := tiktoken.GetEncoding(encoding)
	if err != nil {
		return 0, err
	}
	tokens := enc.Encode(text, nil, nil)
	return len(tokens), nil
}

func (fp *FileProcessor) processPDF(pdfPath string) (string, error) {
	f, r, err := pdf.Open(pdfPath)
	if err != nil {
		return "", fmt.Errorf("failed to open PDF: %v", err)
	}
	defer f.Close()

	var content strings.Builder
	totalPages := r.NumPage()
	tokenCount := 0

	for pageNum := 1; pageNum <= totalPages; pageNum++ {
		p := r.Page(pageNum)
		if p.V.IsNull() {
			continue
		}

		text, err := p.GetPlainText(nil)
		if err != nil {
			return "", fmt.Errorf("failed to extract text from page %d: %v", pageNum, err)
		}

		pageTokens, err := countTokens(text)
		if err != nil {
			return "", fmt.Errorf("failed to count tokens: %v", err)
		}

		if tokenCount+pageTokens > maxTokens {
			logger.Printf("Reached token limit (%d), stopping extraction", maxTokens)
			break
		}

		content.WriteString(text)
		content.WriteString("\n")
		tokenCount += pageTokens
	}

	extractedText := content.String()
	if len(extractedText) == 0 {
		return "", fmt.Errorf("no text content found in PDF")
	}

	logger.Printf("Extracted %d tokens from PDF", tokenCount)
	return extractedText, nil
}

func (fp *FileProcessor) processText(txtPath string) (string, error) {
	content, err := os.ReadFile(txtPath)
	if err != nil {
		return "", fmt.Errorf("failed to read text file: %v", err)
	}
	return string(content), nil
}

func main() {
	http.HandleFunc("/", serveHomePage)
	http.HandleFunc("/ask", handleAPIRequest)
	http.Handle("/uploads/", http.StripPrefix("/uploads/", http.FileServer(http.Dir(uploadPath))))

	logger.Printf("Server starting on port %s", serverPort)
	if err := http.ListenAndServe(serverPort, nil); err != nil {
		logger.Fatalf("Server failed: %v", err)
	}
}

func serveHomePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	http.ServeFile(w, r, "index.html")
}

func handleAPIRequest(w http.ResponseWriter, r *http.Request) {
	startTime := time.Now()
	requestID := fmt.Sprintf("%d", startTime.UnixNano())

	logger.Printf("[%s] New request received", requestID)
	defer logger.Printf("[%s] Request completed in %v", requestID, time.Since(startTime))

	// Set CORS headers
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != "POST" {
		sendErrorResponse(w, requestID, "Method not allowed", nil, http.StatusMethodNotAllowed)
		return
	}

	apiKey := os.Getenv("DEEPSEEK_API_KEY")
	if apiKey == "" {
		sendErrorResponse(w, requestID, "API key not configured", nil, http.StatusInternalServerError)
		return
	}

	// Parse form data
	if err := r.ParseMultipartForm(maxUploadSize); err != nil {
		sendErrorResponse(w, requestID, "Failed to parse form data", err, http.StatusBadRequest)
		return
	}

	question := strings.TrimSpace(r.FormValue("question"))
	if question == "" {
		sendErrorResponse(w, requestID, "Question cannot be empty", nil, http.StatusBadRequest)
		return
	}

	language := r.FormValue("language")
	if language == "" {
		language = "en"
	}

	fileContent, fileName, err := processUploadedFile(r, requestID)
	if err != nil {
		sendErrorResponse(w, requestID, "File processing failed", err, http.StatusInternalServerError)
		return
	}

	// Check if client accepts streaming
	acceptsStream := strings.Contains(r.Header.Get("Accept"), "text/event-stream")

	if acceptsStream {
		handleStreamingRequest(w, r, apiKey, question, fileContent, fileName, language, requestID)
	} else {
		handleRegularRequest(w, r, apiKey, question, fileContent, fileName, language, requestID)
	}
}

func handleStreamingRequest(w http.ResponseWriter, r *http.Request, apiKey, question, fileContent, fileName, language, requestID string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		sendErrorResponse(w, requestID, "Streaming not supported", nil, http.StatusInternalServerError)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	messages := prepareMessages(question, fileContent, fileName, language)
	requestBody := map[string]interface{}{
		"model":       "deepseek-chat",
		"messages":    messages,
		"max_tokens":  4096,
		"temperature": 0.7,
		"top_p":       0.9,
		"stream":      true,
	}

	jsonBody, err := json.Marshal(requestBody)
	if err != nil {
		sendStreamError(w, requestID, "Failed to marshal request", err)
		return
	}

	req, err := http.NewRequestWithContext(ctx, "POST", deepSeekURL, bytes.NewReader(jsonBody))
	if err != nil {
		sendStreamError(w, requestID, "Failed to create request", err)
		return
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	logger.Printf("[%s] Sending streaming request to DeepSeek API", requestID)
	resp, err := apiClient.Do(req)
	if err != nil {
		sendStreamError(w, requestID, "API request failed", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		sendStreamError(w, requestID, fmt.Sprintf("API returned %d", resp.StatusCode), fmt.Errorf("%s", string(body)))
		return
	}

	decoder := json.NewDecoder(resp.Body)
	for {
		select {
		case <-ctx.Done():
			return
		default:
			var event struct {
				Choices []struct {
					Delta struct {
						Content string `json:"content"`
					} `json:"delta"`
				} `json:"choices"`
			}

			if err := decoder.Decode(&event); err != nil {
				if err == io.EOF {
					fmt.Fprintf(w, "event: end\ndata: {}\n\n")
					flusher.Flush()
					return
				}
				sendStreamError(w, requestID, "Failed to decode response", err)
				return
			}

			if len(event.Choices) > 0 && event.Choices[0].Delta.Content != "" {
				fmt.Fprintf(w, "data: %s\n\n", event.Choices[0].Delta.Content)
				flusher.Flush()
			}
		}
	}
}

func handleRegularRequest(w http.ResponseWriter, r *http.Request, apiKey, question, fileContent, fileName, language, requestID string) {
	cacheKey := generateCacheKey(question, fileContent, language)
	if cachedResponse, ok := cache.Load(cacheKey); ok {
		logger.Printf("[%s] Serving cached response", requestID)
		sendSuccessResponse(w, requestID, cachedResponse.(string))
		return
	}

	response, err := sendToDeepSeekAPI(r.Context(), apiKey, question, fileContent, fileName, language, requestID)
	if err != nil {
		sendErrorResponse(w, requestID, "API request failed", err, http.StatusInternalServerError)
		return
	}

	cache.Store(cacheKey, response)
	sendSuccessResponse(w, requestID, response)
}

func sendToDeepSeekAPI(ctx context.Context, apiKey, question, fileContent, fileName, language, requestID string) (string, error) {
	messages := prepareMessages(question, fileContent, fileName, language)
	requestBody := map[string]interface{}{
		"model":       "deepseek-chat",
		"messages":    messages,
		"max_tokens":  4096,
		"temperature": 0.7,
		"top_p":       0.9,
	}

	jsonBody, err := json.Marshal(requestBody)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %v", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", deepSeekURL, bytes.NewReader(jsonBody))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	logger.Printf("[%s] Sending request to DeepSeek API", requestID)
	resp, err := apiClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("API request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("API returned %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("failed to decode response: %v", err)
	}

	if len(result.Choices) == 0 {
		return "", fmt.Errorf("empty response from API")
	}

	return result.Choices[0].Message.Content, nil
}

func processUploadedFile(r *http.Request, requestID string) (string, string, error) {
	file, header, err := r.FormFile("file")
	if err != nil {
		if err == http.ErrMissingFile {
			logger.Printf("[%s] No file uploaded", requestID)
			return "", "", nil
		}
		return "", "", fmt.Errorf("failed to get uploaded file: %v", err)
	}
	defer file.Close()

	logger.Printf("[%s] Processing file: %s (%d bytes)", requestID, header.Filename, header.Size)

	filePath := filepath.Join(uploadPath, fmt.Sprintf("%s_%s", requestID, header.Filename))
	if err := saveFile(file, filePath); err != nil {
		return "", "", fmt.Errorf("failed to save file: %v", err)
	}
	defer os.Remove(filePath)

	fp := FileProcessor{}
	content, err := fp.ProcessFile(filePath)
	if err != nil {
		return "", "", fmt.Errorf("failed to process file: %v", err)
	}

	return content, header.Filename, nil
}

func saveFile(src io.Reader, dstPath string) error {
	dst, err := os.Create(dstPath)
	if err != nil {
		return fmt.Errorf("failed to create file: %v", err)
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		return fmt.Errorf("failed to save file: %v", err)
	}
	return nil
}

func generateCacheKey(question, fileContent, language string) string {
	return fmt.Sprintf("%s|%s|%s", question, fileContent, language)
}

func prepareMessages(question, fileContent, fileName, language string) []map[string]string {
	systemMessage := buildSystemMessage(language, fileName)
	messages := []map[string]string{
		{"role": "system", "content": systemMessage},
	}

	if fileContent != "" {
		messages = append(messages, map[string]string{
			"role":    "user",
			"content": fmt.Sprintf("Вот содержимое файла '%s':\n\n%s\n\nОтветь на вопрос, используя ТОЛЬКО информацию из этого файла.", fileName, fileContent),
		})
	}

	messages = append(messages, map[string]string{
		"role":    "user",
		"content": question,
	})

	return messages
}

func buildSystemMessage(language, fileName string) string {
	var message string

	switch language {
	case "ru":
		message = "Ты - помощник, который всегда отвечает на русском языке. Форматируй ответы с использованием Markdown."
	case "en":
		message = "You are an assistant that always responds in English. Format responses using Markdown."
	default:
		message = "You are an assistant. Format responses using Markdown."
	}

	if fileName != "" {
		message += fmt.Sprintf("\n\nПользователь прикрепил файл: %s. Учитывай его содержимое при ответе.", fileName)
	}

	return message
}

func sendSuccessResponse(w http.ResponseWriter, requestID, response string) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]string{
		"response": response,
	}); err != nil {
		logger.Printf("[%s] Failed to encode response: %v", requestID, err)
	}
}

func sendErrorResponse(w http.ResponseWriter, requestID, message string, err error, status int) {
	logger.Printf("[%s] Error: %s - %v", requestID, message, err)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	response := map[string]string{
		"error": message,
	}
	if err != nil {
		response["details"] = err.Error()
	}

	if err := json.NewEncoder(w).Encode(response); err != nil {
		logger.Printf("[%s] Failed to encode error response: %v", requestID, err)
	}
}

func sendStreamError(w http.ResponseWriter, requestID, message string, err error) {
	logger.Printf("[%s] Stream error: %s - %v", requestID, message, err)

	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "event: error\ndata: %s\n\n", message)
	if err != nil {
		fmt.Fprintf(w, "data: %s\n\n", err.Error())
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}
