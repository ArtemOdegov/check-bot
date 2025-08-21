package security

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"testing"
)

func TestFileValidator_ValidateFile(t *testing.T) {
	validator := NewFileValidator(5 << 20) // 5MB

	tests := []struct {
		name     string
		filename string
		content  []byte
		wantErr  bool
	}{
		{
			name:     "Valid PDF",
			filename: "test.pdf",
			content:  []byte("%PDF-1.4\n%test content"),
			wantErr:  false,
		},
		{
			name:     "Invalid PDF content",
			filename: "test.pdf",
			content:  []byte("Not a PDF file"),
			wantErr:  true,
		},
		{
			name:     "Valid TXT",
			filename: "test.txt",
			content:  []byte("Plain text content"),
			wantErr:  false,
		},
		{
			name:     "Oversized file",
			filename: "large.txt",
			content:  make([]byte, 6<<20), // 6MB
			wantErr:  true,
		},
		{
			name:     "Invalid extension",
			filename: "test.exe",
			content:  []byte("some content"),
			wantErr:  true,
		},
		{
			name:     "Valid DOCX",
			filename: "test.docx",
			content:  []byte("PK\x03\x04test content"), // DOCX signature
			wantErr:  false,
		},
		{
			name:     "Invalid DOCX content",
			filename: "test.docx",
			content:  []byte("Not a DOCX file"),
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Создаем multipart форму с файлом
			body := &bytes.Buffer{}
			writer := multipart.NewWriter(body)

			part, err := writer.CreateFormFile("file", tt.filename)
			if err != nil {
				t.Fatal(err)
			}

			_, err = part.Write(tt.content)
			if err != nil {
				t.Fatal(err)
			}
			writer.Close()

			// Создаем HTTP запрос
			req, err := http.NewRequest("POST", "/upload", body)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", writer.FormDataContentType())

			// Парсим multipart форму
			err = req.ParseMultipartForm(10 << 20)
			if err != nil {
				t.Fatal(err)
			}

			// Получаем FileHeader
			file, fileHeader, err := req.FormFile("file")
			if err != nil {
				t.Fatal(err)
			}
			file.Close()

			// Тестируем валидатор
			err = validator.ValidateFile(fileHeader)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateFile() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestFileValidator_SanitizeFilename(t *testing.T) {
	validator := NewFileValidator(5 << 20)

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Remove dangerous chars",
			input:    "file../name*with?dangerous<chars",
			expected: "file__name_with_dangerous_chars",
		},
		{
			name:     "Truncate long filename",
			input:    "very_long_filename_that_exceeds_the_maximum_allowed_length_and_should_be_truncated_with_extension.txt",
			expected: "very_long_filename_that_exceeds_the_maximum_allowed_length_and_should_be_truncated_with_exte.txt",
		},
		{
			name:     "Normal filename",
			input:    "normal-file.pdf",
			expected: "normal-file.pdf",
		},
		{
			name:     "Multiple dangerous chars",
			input:    "file/with*multiple?dangerous<chars>and|pipes",
			expected: "file_with_multiple_dangerous_chars_and_pipes",
		},
		{
			name:     "Long filename without extension",
			input:    "very_long_filename_without_extension_that_should_be_truncated_properly",
			expected: "very_long_filename_without_extension_that_should_be_truncated_properly",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := validator.SanitizeFilename(tt.input)
			if result != tt.expected {
				t.Errorf("SanitizeFilename() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestFileValidator_EdgeCases(t *testing.T) {
	validator := NewFileValidator(1 << 10) // 1KB

	tests := []struct {
		name     string
		filename string
		content  []byte
		wantErr  bool
	}{
		{
			name:     "Empty file",
			filename: "empty.txt",
			content:  []byte{},
			wantErr:  false,
		},
		{
			name:     "Small file",
			filename: "small.txt",
			content:  []byte("a"),
			wantErr:  false,
		},
		{
			name:     "File with only extension",
			filename: ".txt",
			content:  []byte("content"),
			wantErr:  true, // Нет расширения
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Создаем multipart форму
			body := &bytes.Buffer{}
			writer := multipart.NewWriter(body)

			part, err := writer.CreateFormFile("file", tt.filename)
			if err != nil {
				t.Fatal(err)
			}

			_, err = part.Write(tt.content)
			if err != nil {
				t.Fatal(err)
			}
			writer.Close()

			// Создаем и парсим запрос
			req, err := http.NewRequest("POST", "/upload", body)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", writer.FormDataContentType())
			err = req.ParseMultipartForm(10 << 20)
			if err != nil {
				t.Fatal(err)
			}

			file, fileHeader, err := req.FormFile("file")
			if err != nil {
				t.Fatal(err)
			}
			file.Close()

			err = validator.ValidateFile(fileHeader)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateFile() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
