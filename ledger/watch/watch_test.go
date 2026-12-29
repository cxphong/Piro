package watch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"omnipay/ledger"
)

// rig giả lập phần kiểm tra và phần gửi, để test không cần database.
type rig struct {
	*Watcher
	problems []ledger.Problem
	checkErr error
	sendErr  error
	sent     []string
}

func newRig() *rig {
	r := &rig{}
	r.Watcher = &Watcher{
		Check: func(context.Context) ([]ledger.Problem, error) { return r.problems, r.checkErr },
		Send: func(_ context.Context, text string) error {
			if r.sendErr != nil {
				return r.sendErr
			}
			r.sent = append(r.sent, text)
			return nil
		},
	}
	return r
}

func (r *rig) wantSent(t *testing.T, step string, n int) {
	t.Helper()
	r.Once(t.Context())
	if len(r.sent) != n {
		t.Fatalf("%s: muốn đã gửi %d tin, có %d: %q", step, n, len(r.sent), r.sent)
	}
}

func TestWatch_TellsOnce(t *testing.T) {
	r := newRig()
	a, b := ledger.Problem{Key: "a", Detail: "chuyện A"}, ledger.Problem{Key: "b", Detail: "chuyện B"}
	r.wantSent(t, "ổn", 0)
	r.problems = []ledger.Problem{a}
	r.wantSent(t, "có A", 1)
	r.wantSent(t, "A vẫn còn", 1)
	r.problems = []ledger.Problem{a, b}
	r.wantSent(t, "thêm B", 2)
	if strings.Contains(r.sent[1], "chuyện A") || !strings.Contains(r.sent[1], "chuyện B") {
		t.Fatalf("tin thứ hai chỉ được nói B: %q", r.sent[1])
	}
	r.problems = []ledger.Problem{b}
	r.wantSent(t, "A hết", 2)
	r.problems = []ledger.Problem{a, b}
	r.wantSent(t, "A bị lại", 3)
}

func TestWatch_RetriesFailedSend(t *testing.T) {
	r := newRig()
	r.problems = []ledger.Problem{{Key: "a", Detail: "chuyện A"}}
	r.sendErr = errors.New("mạng hỏng")
	r.wantSent(t, "gửi hỏng", 0)
	r.sendErr = nil
	r.wantSent(t, "gửi lại", 1)
	r.wantSent(t, "đã gửi rồi", 1)
}

func TestWatch_CheckFailure(t *testing.T) {
	r := newRig()
	r.problems = []ledger.Problem{{Key: "a", Detail: "chuyện A"}}
	r.wantSent(t, "có A", 1)
	r.checkErr = errors.New("mất database")
	r.wantSent(t, "không kiểm tra được", 2)
	r.wantSent(t, "vẫn không kiểm tra được", 2)
	r.checkErr = nil
	r.wantSent(t, "kiểm tra lại được, A vẫn còn", 2)
}

func TestWatch_LongListIsCut(t *testing.T) {
	r := newRig()
	for i := range 50 {
		r.problems = append(r.problems, ledger.Problem{Key: strings.Repeat("x", i+1), Detail: "chuyện"})
	}
	r.wantSent(t, "50 chuyện", 1)
	if n := strings.Count(r.sent[0], "\n"); n != maxLines+1 {
		t.Fatalf("muốn %d dòng, có %d", maxLines+1, n)
	}
}

func TestWebhook(t *testing.T) {
	var got string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = string(raw)
		w.WriteHeader(status)
	}))
	send := Webhook(srv.URL + "/bi-mat")
	if err := send(t.Context(), "xin chào"); err != nil || got != `{"text":"xin chào"}` {
		t.Fatalf("lỗi %v, nhận được %s", err, got)
	}
	status = http.StatusInternalServerError
	if err := send(t.Context(), "x"); err == nil {
		t.Fatal("webhook trả 500 thì phải là lỗi")
	}
	srv.Close()
	if err := send(t.Context(), "x"); err == nil || strings.Contains(err.Error(), "bi-mat") {
		t.Fatalf("phải có lỗi và không lộ địa chỉ, nhận được %v", err)
	}
}
