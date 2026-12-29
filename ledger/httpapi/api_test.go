package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"omnipay/ledger"
	"omnipay/ledger/internal/testdb"
)

const token = "token-chi-dung-cho-test-0123456789"

type client struct {
	t *testing.T
	h http.Handler
}

func newClient(t *testing.T) client {
	pool := testdb.New(t)
	if err := ledger.CreateSchema(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	return client{t, New(ledger.New(pool), token)}
}

func (c client) do(method, path, auth, body string) (int, map[string]any) {
	c.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil && w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
		c.t.Fatalf("%s %s: response không phải JSON: %s", method, path, w.Body)
	}
	return w.Code, out
}

// want gửi request có token rồi so status, và so mã lỗi nếu có.
func (c client) want(status int, code, method, path, body string) map[string]any {
	c.t.Helper()
	got, out := c.do(method, path, "Bearer "+token, body)
	gotCode := ""
	if e, ok := out["error"].(map[string]any); ok {
		gotCode, _ = e["code"].(string)
	}
	if got != status || gotCode != code {
		c.t.Fatalf("%s %s: muốn %d %q, nhận được %d %v", method, path, status, code, got, out)
	}
	return out
}

func (c client) wantShop(pending, available, held string) {
	c.t.Helper()
	b := c.want(200, "", "GET", "/v1/shops/ABC/balance?currency=USDT", "")
	if b["pending"] != pending || b["available"] != available || b["held"] != held {
		c.t.Fatalf("muốn chưa rút được %s, rút được %s, đang giữ %s; nhận được %v", pending, available, held, b)
	}
}

const at = `{"occurred_at":"2026-12-24T12:00:00Z"}`

func payment(id string) string {
	return fmt.Sprintf(`{"payment_id":%q,"shop_id":"ABC","provider":"nowpayments","currency":"USDT",
		"amount":"100","fee":"2","occurred_at":"2026-12-24T12:00:00Z"}`, id)
}

func TestAPI_PayThenPayout(t *testing.T) {
	c := newClient(t)
	first := c.want(201, "", "POST", "/v1/payments", payment("123"))
	again := c.want(200, "", "POST", "/v1/payments", payment("123"))
	if again["replayed"] != true || again["transaction_id"] != first["transaction_id"] {
		t.Fatalf("gửi lại phải ra giao dịch cũ: %v rồi %v", first, again)
	}
	c.wantShop("98", "0", "0")
	c.want(201, "", "POST", "/v1/settlements", `{"settlement_id":"7","provider":"nowpayments","currency":"USDT",
		"gross_amount":"100","provider_fee":"1","occurred_at":"2026-12-24T12:00:00Z"}`)
	c.want(201, "", "POST", "/v1/payments/123/release", at)
	c.wantShop("0", "98", "0")

	payout := `{"payout_id":"8","shop_id":"ABC","currency":"USDT","amount":"98"}`
	if h := c.want(200, "", "POST", "/v1/payouts", payout); h["status"] != "holding" || h["amount"] != "98" {
		t.Fatalf("khoản giữ sai: %v", h)
	}
	c.wantShop("0", "0", "98")
	c.want(409, "insufficient_funds", "POST", "/v1/payouts", strings.Replace(payout, `"8"`, `"9"`, 1))
	c.want(201, "", "POST", "/v1/payouts/8/succeeded", at)
	c.want(200, "", "POST", "/v1/payouts/8/succeeded", at)
	c.want(409, "hold_closed", "POST", "/v1/payouts/8/failed", "")
	c.wantShop("0", "0", "0")
}

func TestAPI_Refund(t *testing.T) {
	c := newClient(t)
	c.want(201, "", "POST", "/v1/payments", payment("123"))
	c.want(201, "", "POST", "/v1/payments", payment("124"))
	c.want(404, "payment_not_found", "POST", "/v1/refunds", `{"refund_id":"55","payment_id":"999"}`)
	for range 2 { // gửi lại cũng phải thấy đủ số cần trả khách
		if h := c.want(200, "", "POST", "/v1/refunds", `{"refund_id":"55","payment_id":"123"}`); h["amount"] != "98" || h["customer_amount"] != "100" {
			t.Fatalf("khoản hoàn sai: %v", h)
		}
	}
	c.want(409, "already_refunded", "POST", "/v1/refunds", `{"refund_id":"56","payment_id":"123"}`)
	c.want(409, "idempotency_conflict", "POST", "/v1/refunds", `{"refund_id":"55","payment_id":"124"}`)
	c.want(200, "", "POST", "/v1/refunds/55/failed", "")
	if h := c.want(200, "", "POST", "/v1/refunds", `{"refund_id":"55","payment_id":"123"}`); h["status"] != "released" {
		t.Fatalf("mã hoàn đã thất bại phải báo released: %v", h)
	}
	c.want(200, "", "POST", "/v1/refunds", `{"refund_id":"56","payment_id":"123"}`)
	c.want(400, "invalid_request", "POST", "/v1/refunds/56/succeeded", at) // thiếu paid_from
	c.want(201, "", "POST", "/v1/refunds/56/succeeded", `{"paid_from":"provider","occurred_at":"2026-12-24T12:00:00Z"}`)
	c.want(409, "already_refunded", "POST", "/v1/payments/123/release", at)
	c.wantShop("98", "0", "0")
}

func TestAPI_BadRequests(t *testing.T) {
	c := newClient(t)
	ok := payment("1")
	for name, body := range map[string]string{
		"không phải JSON":    "xin chào",
		"số tiền là số JSON": strings.Replace(ok, `"100"`, `100`, 1),
		"số tiền lẻ":         strings.Replace(ok, `"100"`, `"100.5"`, 1),
		"số tiền âm":         strings.Replace(ok, `"100"`, `"-100"`, 1),
		"số tiền quá dài":    strings.Replace(ok, `"100"`, `"1`+strings.Repeat("0", 60)+`"`, 1),
		"phí lớn hơn tiền":   strings.Replace(ok, `"2"`, `"200"`, 1),
		"field lạ":           strings.Replace(ok, `"fee"`, `"phi"`, 1),
		"thiếu phí":          strings.Replace(ok, `"fee":"2",`, ``, 1),
		"thiếu mã đơn":       strings.Replace(ok, `"1"`, `""`, 1),
		"thiếu shop":         strings.Replace(ok, `"ABC"`, `""`, 1),
		"thiếu nhà cung cấp": strings.Replace(ok, `"nowpayments"`, `""`, 1),
		"thiếu loại tiền":    strings.Replace(ok, `"USDT"`, `""`, 1),
		"thiếu thời điểm":    strings.Replace(ok, `,"occurred_at":"2026-12-24T12:00:00Z"`, ``, 1),
		"ký tự lạ":           strings.Replace(ok, `"ABC"`, `"A\u0000"`, 1),
		"hai object":         ok + ok,
		"body quá lớn":       strings.Replace(ok, "ABC", strings.Repeat("A", 70<<10), 1),
	} {
		t.Run(name, func(t *testing.T) {
			client{t, c.h}.want(400, "invalid_request", "POST", "/v1/payments", body)
		})
	}
	c.want(400, "invalid_request", "POST", "/v1/refunds/a%00b/failed", "")
	c.want(404, "account_not_found", "GET", "/v1/shops/ABC/balance?currency=VND", "")
	c.want(404, "hold_not_found", "POST", "/v1/refunds/1/succeeded", `{"paid_from":"wallet","occurred_at":"2026-12-24T12:00:00Z"}`)
}

func TestAPI_Token(t *testing.T) {
	c := newClient(t)
	for _, auth := range []string{"", "Bearer ", "Bearer sai", token, "Basic " + token} {
		if status, _ := c.do("POST", "/v1/payments", auth, payment("1")); status != 401 {
			t.Errorf("Authorization %q: muốn 401, nhận được %d", auth, status)
		}
	}
	if status, _ := c.do("GET", "/healthz", "", ""); status != 200 {
		t.Errorf("healthz không cần token, nhận được %d", status)
	}
	noToken := client{t, New(nil, "")} // quên đặt token thì phải khóa, không được mở toang
	if status, _ := noToken.do("POST", "/v1/payments", "Bearer ", payment("1")); status != 401 {
		t.Errorf("token rỗng: muốn 401, nhận được %d", status)
	}
}

func TestAPI_LogsRequests(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(old)

	c := newClient(t)
	c.want(404, "payment_not_found", "POST", "/v1/refunds", `{"refund_id":"r9","payment_id":"p9"}`)
	c.do("GET", "/healthz", "", "")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("muốn đúng 1 dòng log, có %q", lines)
	}
	for _, want := range []string{`"level":"WARN"`, `"status":404`, `"refund_id":"r9"`, `"payment_id":"p9"`, `"code":"payment_not_found"`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("log thiếu %s: %s", want, lines[0])
		}
	}
	if strings.Contains(buf.String(), token) {
		t.Error("log lộ token")
	}
}
