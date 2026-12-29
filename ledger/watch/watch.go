// Package watch kiểm tra ledger định kỳ và báo cho người khi có chuyện.
package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"omnipay/ledger"
)

// maxLines giữ cho một tin cảnh báo đọc được. Phần còn lại nằm trong log.
const maxLines = 10

// Watcher nhớ những gì đã báo, nên mỗi chuyện chỉ báo một lần. Hết rồi bị lại thì báo lại.
//
// Trí nhớ nằm trong RAM: khởi động lại thì báo lại những chuyện còn đó. Chạy nhiều bản thì mỗi bản báo một lần.
type Watcher struct {
	Check func(context.Context) ([]ledger.Problem, error)
	Send  func(ctx context.Context, text string) error // nil thì chỉ ghi log

	told map[string]bool
}

// Run kiểm tra ngay, rồi cứ mỗi every lại kiểm tra, tới khi ctx bị hủy.
func (w *Watcher) Run(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		w.Once(ctx)
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// Once kiểm tra một lần và báo những chuyện chưa báo.
func (w *Watcher) Once(ctx context.Context) {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	problems, err := w.Check(checkCtx)
	if ctx.Err() != nil {
		return // đang tắt, không phải lỗi
	}
	next := map[string]bool{}
	if err != nil {
		// Không kiểm tra được cũng phải báo. Im lặng thì người ta tưởng là ổn.
		slog.ErrorContext(ctx, "không kiểm tra được ledger", "error", err)
		problems = []ledger.Problem{{Key: "check_failed", Detail: "không kiểm tra được ledger, xem log"}}
		for key := range w.told { // chưa biết chuyện cũ hết chưa, nên vẫn nhớ
			next[key] = true
		}
	}
	var fresh []ledger.Problem
	for _, p := range problems {
		if w.told[p.Key] {
			next[p.Key] = true
		} else {
			fresh = append(fresh, p)
		}
	}
	slog.InfoContext(ctx, "đã kiểm tra ledger", "problems", len(problems), "new", len(fresh))
	for _, p := range fresh {
		slog.ErrorContext(ctx, "cảnh báo ledger", "key", p.Key, "detail", p.Detail)
	}
	if len(fresh) > 0 {
		if err := w.send(ctx, message(fresh)); err != nil {
			slog.ErrorContext(ctx, "không gửi được cảnh báo, lần sau gửi lại", "error", err)
		} else {
			for _, p := range fresh {
				next[p.Key] = true
			}
		}
	}
	w.told = next
}

func (w *Watcher) send(ctx context.Context, text string) error {
	if w.Send == nil {
		return nil
	}
	return w.Send(ctx, text)
}

func message(problems []ledger.Problem) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Ledger có %d chuyện mới cần xem:", len(problems))
	for i, p := range problems {
		if i == maxLines {
			fmt.Fprintf(&b, "\n... và %d chuyện nữa, xem log", len(problems)-maxLines)
			break
		}
		b.WriteString("\n- " + p.Detail)
	}
	return b.String()
}

// Webhook gửi cảnh báo tới một địa chỉ nhận JSON {"text": "..."}, như incoming webhook của Slack.
func Webhook(address string) func(context.Context, string) error {
	client := &http.Client{Timeout: 10 * time.Second}
	return func(ctx context.Context, text string) error {
		body, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
		if err != nil {
			return errors.New("địa chỉ webhook không hợp lệ")
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			// Địa chỉ webhook là bí mật, mà url.Error in cả địa chỉ ra, nên chỉ lấy lỗi bên trong.
			var u *url.Error
			if errors.As(err, &u) {
				err = u.Err
			}
			return fmt.Errorf("gọi webhook: %w", err)
		}
		defer res.Body.Close()
		if res.StatusCode/100 != 2 {
			return fmt.Errorf("webhook trả %d", res.StatusCode)
		}
		return nil
	}
}
