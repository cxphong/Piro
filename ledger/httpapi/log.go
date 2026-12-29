package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// requestLog gom thông tin của một request, xong việc thì ghi một dòng log.
type requestLog struct {
	http.ResponseWriter
	status int
	code   string // mã lỗi trả cho bên gọi, rỗng nếu thành công
	ids    []any  // mã đơn, mã hoàn, mã trả shop
}

func (l *requestLog) WriteHeader(status int) {
	if l.status == 0 {
		l.status = status
	}
	l.ResponseWriter.WriteHeader(status)
}

type logKey struct{}

// logRequests ghi mỗi request một dòng. Có mã đơn để lần theo một đơn từ đầu tới cuối.
// Không ghi token và không ghi cả body.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l := &requestLog{ResponseWriter: w}
		start := time.Now()
		defer func() {
			if r.URL.Path == "/healthz" && l.status == http.StatusOK {
				return // hệ thống hỏi liên tục, ghi lại chỉ làm rối
			}
			level := slog.LevelInfo
			if l.status >= 400 {
				level = slog.LevelWarn
			}
			if l.status >= 500 || l.status == 0 { // 0 là handler bị panic
				level = slog.LevelError
			}
			attrs := append([]any{"method", r.Method, "path", short(r.URL.Path), "status", l.status, "ms", time.Since(start).Milliseconds()}, l.ids...)
			if l.code != "" {
				attrs = append(attrs, "code", l.code)
			}
			slog.Log(r.Context(), level, "request", attrs...)
		}()
		next.ServeHTTP(l, r.WithContext(context.WithValue(r.Context(), logKey{}, l)))
	})
}

// note thêm mã nghiệp vụ vào dòng log của request này.
func note(r *http.Request, name, id string) {
	if l, ok := r.Context().Value(logKey{}).(*requestLog); ok {
		l.ids = append(l.ids, name, short(id))
	}
}

// short cắt chuỗi do bên gọi gửi, để không ai làm phình log được.
func short(s string) string {
	if r := []rune(s); len(r) > 100 {
		return string(r[:100]) + "..."
	}
	return s
}
