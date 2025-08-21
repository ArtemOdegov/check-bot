// security/filevalidator.go
package security

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
)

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
	// Проверка размера файла
	if fileHeader.Size > fv.maxSize {
		return fmt.Errorf("file size exceeds limit: %d bytes", fv.maxSize)
	}

	// Проверка расширения файла
	ext := strings.ToLower(filepath.Ext(fileHeader.Filename))
	if _, allowed := fv.allowedTypes[ext]; !allowed {
		return fmt.Errorf("unsupported file type: %s", ext)
	}

	// Проверка MIME type по содержимому
	file, err := fileHeader.Open()
	if err != nil {
		return fmt.Errorf("failed to open file: %v", err)
	}
	defer file.Close()

	// Читаем первые 512 байт для определения MIME type
	buffer := make([]byte, 512)
	_, err = file.Read(buffer)
	if err != nil && err != io.EOF {
		return fmt.Errorf("failed to read file: %v", err)
	}

	// Определяем MIME type
	mimeType := http.DetectContentType(buffer)
	expectedMime, exists := fv.allowedTypes[ext]
	if exists && !strings.HasPrefix(mimeType, expectedMime) {
		return fmt.Errorf("file content doesn't match extension: expected %s, got %s", expectedMime, mimeType)
	}

	// Дополнительные проверки для специфичных форматов
	switch ext {
	case ".pdf":
		if err := fv.validatePDF(buffer); err != nil {
			return err
		}
	case ".docx":
		if err := fv.validateDOCX(buffer); err != nil {
			return err
		}
	}

	return nil
}

func (fv *FileValidator) validatePDF(buffer []byte) error {
	// PDF должен начинаться с "%PDF"
	if !bytes.HasPrefix(buffer, []byte("%PDF")) {
		return fmt.Errorf("invalid PDF file: missing PDF signature")
	}
	return nil
}

func (fv *FileValidator) validateDOCX(buffer []byte) error {
	// DOCX должен начинаться с PK (zip archive)
	if !bytes.HasPrefix(buffer, []byte("PK")) {
		return fmt.Errorf("invalid DOCX file: not a valid zip archive")
	}
	return nil
}

func (fv *FileValidator) SanitizeFilename(filename string) string {
	// Удаляем опасные символы
	dangerousChars := []string{"..", "/", "\\", ":", "*", "?", "\"", "<", ">", "|"}
	for _, char := range dangerousChars {
		filename = strings.ReplaceAll(filename, char, "_")
	}

	// Ограничиваем длину имени файла
	if len(filename) > 100 {
		ext := filepath.Ext(filename)
		name := filename[:100-len(ext)]
		filename = name + ext
	}

	return filename
}
