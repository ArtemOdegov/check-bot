package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
	"github.com/ledongthuc/pdf"
	"github.com/pkoukk/tiktoken-go"
	"golang.org/x/time/rate"
)

const (
	deepSeekURL   = "https://api.deepseek.com/v1/chat/completions"
	serverPort    = ":8080"
	apiTimeout    = 300 * time.Second
	uploadPath    = "./uploads"
	maxUploadSize = 10 << 20 // 10 MB
	maxTokens     = 3500
)

var (
	apiClient = &http.Client{
		Timeout: apiTimeout,
	}
	cache             sync.Map
	logger            = log.New(os.Stdout, "[DEEPSEEK-API] ", log.LstdFlags|log.Lshortfile)
	securityLogger    = log.New(os.Stdout, "[SECURITY] ", log.LstdFlags|log.Lshortfile)
	ipRateLimiter     = NewIPRateLimiter(rate.Limit(10), 20) // 10 req/sec, burst 20
	fileValidator     = NewFileValidator(maxUploadSize)
	securityAudit     = NewSecurityAudit(securityLogger)
	enhancedProcessor = NewEnhancedFileProcessor(maxUploadSize)
)

// IPRateLimiter структура для rate limiting по IP
type IPRateLimiter struct {
	ips map[string]*rate.Limiter
	mu  *sync.RWMutex
	r   rate.Limit
	b   int
}

func NewIPRateLimiter(r rate.Limit, b int) *IPRateLimiter {
	return &IPRateLimiter{
		ips: make(map[string]*rate.Limiter),
		mu:  &sync.RWMutex{},
		r:   r,
		b:   b,
	}
}

func (i *IPRateLimiter) AddIP(ip string) *rate.Limiter {
	i.mu.Lock()
	defer i.mu.Unlock()

	limiter := rate.NewLimiter(i.r, i.b)
	i.ips[ip] = limiter

	return limiter
}

func (i *IPRateLimiter) GetLimiter(ip string) *rate.Limiter {
	i.mu.Lock()
	limiter, exists := i.ips[ip]
	if !exists {
		i.mu.Unlock()
		return i.AddIP(ip)
	}
	i.mu.Unlock()

	return limiter
}

// FileValidator структура для валидации файлов
type FileValidator struct {
	allowedTypes map[string]string
	maxSize      int64
}

func NewFileValidator(maxSize int64) *FileValidator {
	return &FileValidator{
		maxSize: maxSize,
		allowedTypes: map[string]string{
			".pdf":  "application/pdf",
			".txt":  "text/plain",
			".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		},
	}
}

func (fv *FileValidator) ValidateFile(fileHeader *multipart.FileHeader) error {
	if fileHeader.Size > fv.maxSize {
		return fmt.Errorf("file size exceeds limit: %d bytes", fv.maxSize)
	}

	ext := strings.ToLower(filepath.Ext(fileHeader.Filename))
	if _, allowed := fv.allowedTypes[ext]; !allowed {
		return fmt.Errorf("unsupported file type: %s", ext)
	}

	file, err := fileHeader.Open()
	if err != nil {
		return fmt.Errorf("failed to open file: %v", err)
	}
	defer file.Close()

	buffer := make([]byte, 512)
	_, err = file.Read(buffer)
	if err != nil && err != io.EOF {
		return fmt.Errorf("failed to read file: %v", err)
	}

	mimeType := http.DetectContentType(buffer)
	expectedMime, exists := fv.allowedTypes[ext]
	if exists && !strings.HasPrefix(mimeType, expectedMime) {
		return fmt.Errorf("file content doesn't match extension: expected %s, got %s", expectedMime, mimeType)
	}

	switch ext {
	case ".pdf":
		if !bytes.HasPrefix(buffer, []byte("%PDF")) {
			return fmt.Errorf("invalid PDF file: missing PDF signature")
		}
	case ".docx":
		if !bytes.HasPrefix(buffer, []byte("PK")) {
			return fmt.Errorf("invalid DOCX file: not a valid zip archive")
		}
	}

	return nil
}

func (fv *FileValidator) SanitizeFilename(filename string) string {
	dangerousChars := []string{"..", "/", "\\", ":", "*", "?", "\"", "<", ">", "|"}
	for _, char := range dangerousChars {
		filename = strings.ReplaceAll(filename, char, "_")
	}

	if len(filename) > 100 {
		ext := filepath.Ext(filename)
		name := filename[:100-len(ext)]
		filename = name + ext
	}

	return filename
}

// SecurityAudit структура для аудита безопасности
type SecurityAudit struct {
	logger *log.Logger
}

func NewSecurityAudit(logger *log.Logger) *SecurityAudit {
	return &SecurityAudit{logger: logger}
}

func (sa *SecurityAudit) LogRequest(r *http.Request, requestID string) {
	sa.logger.Printf("[%s] %s %s from %s", requestID, r.Method, r.URL.Path, getRealIP(r))
}

func (sa *SecurityAudit) LogRateLimitHit(r *http.Request, requestID string) {
	sa.logger.Printf("[RATE_LIMIT][%s] Rate limit hit for %s", requestID, getRealIP(r))
}

func (sa *SecurityAudit) LogFileValidation(r *http.Request, requestID, filename string, success bool) {
	status := "SUCCESS"
	if !success {
		status = "FAILED"
	}
	sa.logger.Printf("[FILE_VALIDATION][%s] %s - %s from %s", requestID, filename, status, getRealIP(r))
}

// EnhancedFileProcessor с валидацией
type EnhancedFileProcessor struct {
	validator *FileValidator
}

func NewEnhancedFileProcessor(maxFileSize int64) *EnhancedFileProcessor {
	return &EnhancedFileProcessor{
		validator: NewFileValidator(maxFileSize),
	}
}

func (efp *EnhancedFileProcessor) ProcessFileWithValidation(fileHeader *multipart.FileHeader) (string, string, error) {
	if err := efp.validator.ValidateFile(fileHeader); err != nil {
		return "", "", fmt.Errorf("file validation failed: %v", err)
	}

	safeFilename := efp.validator.SanitizeFilename(fileHeader.Filename)

	fp := FileProcessor{}
	filePath := filepath.Join(uploadPath, safeFilename)

	file, err := fileHeader.Open()
	if err != nil {
		return "", "", fmt.Errorf("failed to open file: %v", err)
	}
	defer file.Close()

	if err := saveFile(file, filePath); err != nil {
		return "", "", fmt.Errorf("failed to save file: %v", err)
	}
	defer os.Remove(filePath)

	content, err := fp.ProcessFile(filePath)
	if err != nil {
		return "", "", fmt.Errorf("failed to process file: %v", err)
	}

	return content, safeFilename, nil
}

// Middleware функции
func RateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := getRealIP(r)
		limiter := ipRateLimiter.GetLimiter(ip)

		if !limiter.Allow() {
			securityAudit.LogRateLimitHit(r, "RATE_LIMIT")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			json.NewEncoder(w).Encode(map[string]string{
				"error": "Rate limit exceeded. Please try again later.",
			})
			return
		}

		next.ServeHTTP(w, r)
	})
}

func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")

		next.ServeHTTP(w, r)
	})
}

func CORSMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowedOrigins := []string{"https://yourdomain.com", "http://localhost:3000", "http://localhost:8080"}

		allowed := false
		for _, o := range allowedOrigins {
			if origin == o {
				allowed = true
				break
			}
		}

		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
		w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS, PUT, DELETE")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Requested-With")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Max-Age", "86400")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func getRealIP(r *http.Request) string {
	if ip := r.Header.Get("X-Real-IP"); ip != "" {
		return ip
	}
	if ip := r.Header.Get("X-Forwarded-For"); ip != "" {
		return ip
	}
	return r.RemoteAddr
}

// Остальные структуры и функции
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

func main() {
	// Создаем основной handler
	mainHandler := http.HandlerFunc(handleAPIRequest)

	// Применяем middleware в правильном порядке
	chainedHandler := CORSMiddleware(
		SecurityHeadersMiddleware(
			RateLimitMiddleware(mainHandler),
		),
	)

	http.HandleFunc("/", serveHomePage)
	http.Handle("/ask", chainedHandler)
	http.Handle("/uploads/", http.StripPrefix("/uploads/", http.FileServer(http.Dir(uploadPath))))

	logger.Printf("Server starting on port %s", serverPort)
	logger.Printf("Security features enabled: Rate limiting, File validation, CORS, Security headers")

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

	securityAudit.LogRequest(r, requestID)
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

	acceptsStream := strings.Contains(r.Header.Get("Accept"), "text/event-stream")

	if acceptsStream {
		handleStreamingRequest(w, r, apiKey, question, fileContent, fileName, language, requestID)
	} else {
		handleRegularRequest(w, r, apiKey, question, fileContent, fileName, language, requestID)
	}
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

	content, fileName, err := enhancedProcessor.ProcessFileWithValidation(header)
	if err != nil {
		securityAudit.LogFileValidation(r, requestID, header.Filename, false)
		return "", "", err
	}

	securityAudit.LogFileValidation(r, requestID, header.Filename, true)
	return content, fileName, nil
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
