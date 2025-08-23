package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
	"github.com/ledongthuc/pdf"
	"github.com/pkg/errors"
	"github.com/pkoukk/tiktoken-go"
	"github.com/sirupsen/logrus"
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
		Transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
		},
	}
	cache             sync.Map
	ipRateLimiter     = NewIPRateLimiter(rate.Limit(10), 20) // 10 req/sec, burst 20
	fileValidator     = NewFileValidator(maxUploadSize)
	enhancedProcessor = NewEnhancedFileProcessor(maxUploadSize)
	log               = logrus.New()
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
			log.WithFields(logrus.Fields{
				"ip":         ip,
				"path":       r.URL.Path,
				"method":     r.Method,
				"user_agent": r.UserAgent(),
				"rate_limit": "exceeded",
			}).Warn("Rate limit exceeded")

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

// LoggingMiddleware для structured logging
func LoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startTime := time.Now()
		requestID := fmt.Sprintf("%d", startTime.UnixNano())
		ip := getRealIP(r)

		// Создаем логгер с контекстом запроса
		requestLogger := log.WithFields(logrus.Fields{
			"request_id": requestID,
			"method":     r.Method,
			"path":       r.URL.Path,
			"ip":         ip,
			"user_agent": r.UserAgent(),
			"referer":    r.Referer(),
		})

		// Добавляем context с логгером и request ID
		ctx := context.WithValue(r.Context(), "logger", requestLogger)
		ctx = context.WithValue(ctx, "request_id", requestID)
		r = r.WithContext(ctx)

		// Логируем начало запроса
		requestLogger.Info("Request started")

		// Обертываем ResponseWriter для захвата статуса кода
		wrappedWriter := &responseWriter{w, http.StatusOK}

		next.ServeHTTP(wrappedWriter, r)

		// Логируем завершение запроса
		duration := time.Since(startTime)
		requestLogger.WithFields(logrus.Fields{
			"status_code": wrappedWriter.statusCode,
			"duration_ms": duration.Milliseconds(),
			"duration":    duration.String(),
		}).Info("Request completed")
	})
}

// responseWriter для захвата статуса кода
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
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

// getLoggerFromContext возвращает логгер из контекста
func getLoggerFromContext(ctx context.Context) *logrus.Entry {
	if logger, ok := ctx.Value("logger").(*logrus.Entry); ok {
		return logger
	}
	return log.WithField("context", "no_logger")
}

// getRequestIDFromContext возвращает request ID из контекста
func getRequestIDFromContext(ctx context.Context) string {
	if requestID, ok := ctx.Value("request_id").(string); ok {
		return requestID
	}
	return "unknown"
}

// Остальные структуры и функции
type FileProcessor struct{}

func (fp *FileProcessor) ProcessFile(filePath string) (string, error) {
	ext := strings.ToLower(filepath.Ext(filePath))

	log.WithFields(logrus.Fields{
		"file_path": filePath,
		"file_type": ext,
	}).Debug("Processing file")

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
		return "", errors.Wrap(err, "failed to open PDF")
	}
	defer f.Close()

	var content strings.Builder
	totalPages := r.NumPage()
	tokenCount := 0

	log.WithField("total_pages", totalPages).Debug("PDF processing started")

	for pageNum := 1; pageNum <= totalPages; pageNum++ {
		p := r.Page(pageNum)
		if p.V.IsNull() {
			continue
		}

		text, err := p.GetPlainText(nil)
		if err != nil {
			return "", errors.Wrapf(err, "failed to extract text from page %d", pageNum)
		}

		pageTokens, err := countTokens(text)
		if err != nil {
			return "", errors.Wrap(err, "failed to count tokens")
		}

		if tokenCount+pageTokens > maxTokens {
			log.WithFields(logrus.Fields{
				"current_tokens": tokenCount,
				"page_tokens":    pageTokens,
				"max_tokens":     maxTokens,
			}).Warn("Reached token limit, stopping extraction")
			break
		}

		content.WriteString(text)
		content.WriteString("\n")
		tokenCount += pageTokens
	}

	extractedText := content.String()
	if len(extractedText) == 0 {
		return "", errors.New("no text content found in PDF")
	}

	log.WithFields(logrus.Fields{
		"total_tokens": tokenCount,
		"text_length":  len(extractedText),
	}).Info("PDF processed successfully")

	return extractedText, nil
}

func (fp *FileProcessor) processText(txtPath string) (string, error) {
	content, err := os.ReadFile(txtPath)
	if err != nil {
		return "", errors.Wrap(err, "failed to read text file")
	}

	log.WithFields(logrus.Fields{
		"file_path":    txtPath,
		"file_size":    len(content),
		"content_type": http.DetectContentType(content),
	}).Debug("Text file processed")

	return string(content), nil
}

func init() {
	// Настройка логирования
	setupLogging()

	if err := initEnvironment(); err != nil {
		log.WithError(err).Fatal("Initialization failed")
	}
}

func setupLogging() {
	// Настройка формата в зависимости от окружения
	if os.Getenv("APP_ENV") == "production" {
		log.SetFormatter(&logrus.JSONFormatter{
			TimestampFormat: "2006-01-02 15:04:05",
			FieldMap: logrus.FieldMap{
				logrus.FieldKeyTime:  "timestamp",
				logrus.FieldKeyLevel: "level",
				logrus.FieldKeyMsg:   "message",
				logrus.FieldKeyFunc:  "caller",
			},
		})
	} else {
		log.SetFormatter(&logrus.TextFormatter{
			FullTimestamp:   true,
			TimestampFormat: "2006-01-02 15:04:05",
			ForceColors:     true,
		})
		log.SetLevel(logrus.DebugLevel)
	}

	log.SetOutput(os.Stdout)
}

func initEnvironment() error {
	if err := godotenv.Load(); err != nil {
		log.Info("No .env file found - using system environment variables")
	}

	if err := os.MkdirAll(uploadPath, os.ModePerm); err != nil {
		return errors.Wrap(err, "failed to create upload directory")
	}

	if os.Getenv("DEEPSEEK_API_KEY") == "" {
		log.Warn("DEEPSEEK_API_KEY environment variable not set")
	}

	return nil
}

func main() {
	// Создаем основной handler
	mainHandler := http.HandlerFunc(handleAPIRequest)

	// Применяем middleware в правильном порядке
	chainedHandler := CORSMiddleware(
		SecurityHeadersMiddleware(
			RateLimitMiddleware(
				LoggingMiddleware(mainHandler),
			),
		),
	)

	http.HandleFunc("/", serveHomePage)
	http.Handle("/ask", chainedHandler)
	http.Handle("/uploads/", http.StripPrefix("/uploads/", http.FileServer(http.Dir(uploadPath))))

	log.WithFields(logrus.Fields{
		"port":            serverPort,
		"max_upload_size": maxUploadSize,
		"api_timeout":     apiTimeout.Seconds(),
	}).Info("Server starting with security features")

	if err := http.ListenAndServe(serverPort, nil); err != nil {
		log.WithError(err).Fatal("Server failed to start")
	}
}

func serveHomePage(w http.ResponseWriter, r *http.Request) {
	logger := getLoggerFromContext(r.Context())

	if r.Method != "GET" {
		logger.WithField("method", r.Method).Warn("Method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	logger.Debug("Serving home page")
	http.ServeFile(w, r, "index.html")
}

func handleAPIRequest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := getLoggerFromContext(ctx)

	defer func() {
		if err := recover(); err != nil {
			logger.WithField("panic", err).Error("Recovered from panic")
			sendErrorResponse(w, ctx, "Internal server error", nil, http.StatusInternalServerError)
		}
	}()

	// Set CORS headers
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

	if r.Method == "OPTIONS" {
		logger.Debug("Handling OPTIONS request")
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != "POST" {
		logger.WithField("method", r.Method).Warn("Method not allowed")
		sendErrorResponse(w, ctx, "Method not allowed", nil, http.StatusMethodNotAllowed)
		return
	}

	apiKey := os.Getenv("DEEPSEEK_API_KEY")
	if apiKey == "" {
		logger.Error("DeepSeek API key not configured")
		sendErrorResponse(w, ctx, "API key not configured", nil, http.StatusInternalServerError)
		return
	}

	if err := r.ParseMultipartForm(maxUploadSize); err != nil {
		logger.WithError(err).Warn("Failed to parse multipart form")
		sendErrorResponse(w, ctx, "Failed to parse form data", err, http.StatusBadRequest)
		return
	}

	question := strings.TrimSpace(r.FormValue("question"))
	if question == "" {
		logger.Warn("Empty question received")
		sendErrorResponse(w, ctx, "Question cannot be empty", nil, http.StatusBadRequest)
		return
	}

	language := r.FormValue("language")
	if language == "" {
		language = "en"
	}

	logger.WithFields(logrus.Fields{
		"question_length": len(question),
		"language":        language,
	}).Debug("Processing request")

	fileContent, fileName, err := processUploadedFile(r, ctx)
	if err != nil {
		logger.WithError(err).Error("File processing failed")
		sendErrorResponse(w, ctx, "File processing failed", err, http.StatusInternalServerError)
		return
	}

	if fileName != "" {
		logger.WithFields(logrus.Fields{
			"file_name":    fileName,
			"content_size": len(fileContent),
		}).Info("File processed successfully")
	}

	acceptsStream := strings.Contains(r.Header.Get("Accept"), "text/event-stream")

	if acceptsStream {
		logger.Debug("Handling streaming request")
		handleStreamingRequest(w, r, apiKey, question, fileContent, fileName, language, ctx)
	} else {
		logger.Debug("Handling regular request")
		handleRegularRequest(w, r, apiKey, question, fileContent, fileName, language, ctx)
	}
}

func processUploadedFile(r *http.Request, ctx context.Context) (string, string, error) {
	logger := getLoggerFromContext(ctx)

	file, header, err := r.FormFile("file")
	if err != nil {
		if err == http.ErrMissingFile {
			logger.Debug("No file uploaded")
			return "", "", nil
		}
		return "", "", errors.Wrap(err, "failed to get uploaded file")
	}
	defer file.Close()

	logger.WithFields(logrus.Fields{
		"file_name": header.Filename,
		"file_size": header.Size,
	}).Info("Processing uploaded file")

	content, fileName, err := enhancedProcessor.ProcessFileWithValidation(header)
	if err != nil {
		logger.WithError(err).WithField("file_name", header.Filename).Error("File validation failed")
		return "", "", err
	}

	logger.WithFields(logrus.Fields{
		"file_name":      fileName,
		"content_length": len(content),
	}).Debug("File processed successfully")

	return content, fileName, nil
}

func handleStreamingRequest(w http.ResponseWriter, r *http.Request, apiKey, question, fileContent, fileName, language string, ctx context.Context) {
	logger := getLoggerFromContext(ctx)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		logger.Error("Streaming not supported by response writer")
		sendErrorResponse(w, ctx, "Streaming not supported", nil, http.StatusInternalServerError)
		return
	}

	ctx, cancel := context.WithCancel(ctx)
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
		logger.WithError(err).Error("Failed to marshal request")
		sendStreamError(w, ctx, "Failed to marshal request", err)
		return
	}

	req, err := http.NewRequestWithContext(ctx, "POST", deepSeekURL, bytes.NewReader(jsonBody))
	if err != nil {
		logger.WithError(err).Error("Failed to create request")
		sendStreamError(w, ctx, "Failed to create request", err)
		return
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	logger.WithField("api_url", deepSeekURL).Info("Sending streaming request to DeepSeek API")

	resp, err := apiClient.Do(req)
	if err != nil {
		logger.WithError(err).Error("API request failed")
		sendStreamError(w, ctx, "API request failed", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		logger.WithFields(logrus.Fields{
			"status_code": resp.StatusCode,
			"response":    string(body),
		}).Error("DeepSeek API returned error")
		sendStreamError(w, ctx, fmt.Sprintf("API returned %d", resp.StatusCode), fmt.Errorf("%s", string(body)))
		return
	}

	decoder := json.NewDecoder(resp.Body)
	for {
		select {
		case <-ctx.Done():
			logger.Debug("Streaming context cancelled")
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
					logger.Debug("Streaming completed successfully")
					return
				}
				logger.WithError(err).Error("Failed to decode streaming response")
				sendStreamError(w, ctx, "Failed to decode response", err)
				return
			}

			if len(event.Choices) > 0 && event.Choices[0].Delta.Content != "" {
				fmt.Fprintf(w, "data: %s\n\n", event.Choices[0].Delta.Content)
				flusher.Flush()
			}
		}
	}
}

func handleRegularRequest(w http.ResponseWriter, r *http.Request, apiKey, question, fileContent, fileName, language string, ctx context.Context) {
	logger := getLoggerFromContext(ctx)

	cacheKey := generateCacheKey(question, fileContent, language)
	if cachedResponse, ok := cache.Load(cacheKey); ok {
		logger.Info("Serving response from cache")
		sendSuccessResponse(w, ctx, cachedResponse.(string))
		return
	}

	response, err := sendToDeepSeekAPI(ctx, apiKey, question, fileContent, fileName, language)
	if err != nil {
		logger.WithError(err).Error("DeepSeek API request failed")
		sendErrorResponse(w, ctx, "API request failed", err, http.StatusInternalServerError)
		return
	}

	cache.Store(cacheKey, response)
	sendSuccessResponse(w, ctx, response)
}

func sendToDeepSeekAPI(ctx context.Context, apiKey, question, fileContent, fileName, language string) (string, error) {
	logger := getLoggerFromContext(ctx)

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
		return "", errors.Wrap(err, "failed to marshal request")
	}

	req, err := http.NewRequestWithContext(ctx, "POST", deepSeekURL, bytes.NewReader(jsonBody))
	if err != nil {
		return "", errors.Wrap(err, "failed to create request")
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	logger.Debug("Sending request to DeepSeek API")

	startTime := time.Now()
	resp, err := apiClient.Do(req)
	apiDuration := time.Since(startTime)

	if err != nil {
		logger.WithError(err).WithField("duration_ms", apiDuration.Milliseconds()).Error("API request failed")
		return "", errors.Wrap(err, "API request failed")
	}
	defer resp.Body.Close()

	logger.WithFields(logrus.Fields{
		"status_code": resp.StatusCode,
		"duration_ms": apiDuration.Milliseconds(),
	}).Info("DeepSeek API response received")

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		logger.WithFields(logrus.Fields{
			"status_code": resp.StatusCode,
			"response":    string(body),
		}).Error("DeepSeek API returned error")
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
		logger.WithError(err).Error("Failed to decode API response")
		return "", errors.Wrap(err, "failed to decode response")
	}

	if len(result.Choices) == 0 {
		logger.Error("Empty response from DeepSeek API")
		return "", errors.New("empty response from API")
	}

	responseLength := len(result.Choices[0].Message.Content)
	logger.WithField("response_length", responseLength).Debug("API response processed")

	return result.Choices[0].Message.Content, nil
}

func saveFile(src io.Reader, dstPath string) error {
	dst, err := os.Create(dstPath)
	if err != nil {
		return errors.Wrap(err, "failed to create file")
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		return errors.Wrap(err, "failed to save file")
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

func sendSuccessResponse(w http.ResponseWriter, ctx context.Context, response string) {
	logger := getLoggerFromContext(ctx)

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]string{
		"response": response,
	}); err != nil {
		logger.WithError(err).Error("Failed to encode success response")
	}
}

func sendErrorResponse(w http.ResponseWriter, ctx context.Context, message string, err error, status int) {
	logger := getLoggerFromContext(ctx)

	logFields := logrus.Fields{
		"status_code": status,
		"error":       message,
	}

	if err != nil {
		logFields["error_details"] = err.Error()
		logger.WithFields(logFields).Error("Request failed with error")
	} else {
		logger.WithFields(logFields).Warn("Request failed")
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	response := map[string]string{
		"error": message,
	}
	if err != nil {
		response["details"] = err.Error()
	}

	if err := json.NewEncoder(w).Encode(response); err != nil {
		logger.WithError(err).Error("Failed to encode error response")
	}
}

func sendStreamError(w http.ResponseWriter, ctx context.Context, message string, err error) {
	logger := getLoggerFromContext(ctx)

	logFields := logrus.Fields{"error": message}
	if err != nil {
		logFields["error_details"] = err.Error()
		logger.WithFields(logFields).Error("Stream error occurred")
	} else {
		logger.WithFields(logFields).Warn("Stream error occurred")
	}

	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "event: error\ndata: %s\n\n", message)
	if err != nil {
		fmt.Fprintf(w, "data: %s\n\n", err.Error())
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}
