package logger

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/sirupsen/logrus"
)

var (
	Log *logrus.Logger
)

func init() {
	Log = logrus.New()

	// Настройка формата
	Log.SetFormatter(&logrus.JSONFormatter{
		TimestampFormat: "2006-01-02 15:04:05",
		FieldMap: logrus.FieldMap{
			logrus.FieldKeyTime:  "timestamp",
			logrus.FieldKeyLevel: "level",
			logrus.FieldKeyMsg:   "message",
			logrus.FieldKeyFunc:  "caller",
		},
	})

	Log.SetOutput(os.Stdout)
	Log.SetLevel(logrus.InfoLevel)
}

// WithRequest создает логгер с контекстом запроса
func WithRequest(requestID, method, path, ip string) *logrus.Entry {
	return Log.WithFields(logrus.Fields{
		"request_id": requestID,
		"method":     method,
		"path":       path,
		"ip":         ip,
	})
}

// WithError добавляет stack trace к ошибке
func WithError(err error) *logrus.Entry {
	if err == nil {
		return logrus.NewEntry(Log)
	}

	// Получаем информацию о caller
	pc, file, line, ok := runtime.Caller(1)
	var caller string
	if ok {
		funcName := runtime.FuncForPC(pc).Name()
		caller = fmt.Sprintf("%s:%d %s", file, line, funcName)
	}

	return Log.WithFields(logrus.Fields{
		"error":  err.Error(),
		"caller": caller,
	})
}

// Helper функция для получения caller информации
func getCaller() string {
	pc, file, line, ok := runtime.Caller(2)
	if !ok {
		return ""
	}

	funcName := runtime.FuncForPC(pc).Name()
	// Убираем путь к файлу, оставляем только имя
	if idx := strings.LastIndex(file, "/"); idx >= 0 {
		file = file[idx+1:]
	}

	return fmt.Sprintf("%s:%d %s", file, line, funcName)
}
