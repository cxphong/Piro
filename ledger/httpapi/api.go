// Package httpapi cho service khác gọi ledger qua HTTP.
package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"omnipay/ledger"
)

const (
	maxBody        = 64 << 10
	requestTimeout = 10 * time.Second
)

type api struct{ l *ledger.Ledger }

// New trả về handler. Mọi đường dẫn /v1 đều cần header "Authorization: Bearer <token>".
func New(l *ledger.Ledger, token string) http.Handler {
	a := api{l}
	v1 := http.NewServeMux()
	v1.HandleFunc("POST /v1/payments", a.paymentReceived)
	v1.HandleFunc("POST /v1/payments/{id}/release", a.releaseShopFunds)
	v1.HandleFunc("POST /v1/settlements", a.providerSettled)
	v1.HandleFunc("POST /v1/refunds", a.startRefund)
	v1.HandleFunc("POST /v1/refunds/{id}/succeeded", a.refundSucceeded)
	v1.HandleFunc("POST /v1/refunds/{id}/failed", a.refundFailed)
	v1.HandleFunc("POST /v1/payouts", a.startPayout)
	v1.HandleFunc("POST /v1/payouts/{id}/succeeded", a.payoutSucceeded)
	v1.HandleFunc("POST /v1/payouts/{id}/failed", a.payoutFailed)
	v1.HandleFunc("GET /v1/shops/{id}/balance", a.shopBalance)

	mux := http.NewServeMux()
	mux.Handle("/v1/", requireToken(token, v1))
	mux.HandleFunc("GET /healthz", a.health)
	return logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !utf8.ValidString(r.URL.Path) || strings.ContainsRune(r.URL.Path+r.URL.Query().Get("currency"), 0) {
			writeError(w, http.StatusBadRequest, "invalid_request", "đường dẫn có ký tự lạ")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
}

func requireToken(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		sum := sha256.Sum256([]byte(got))
		if token == "" || !ok || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "thiếu token hoặc token sai")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type happened struct {
	OccurredAt time.Time `json:"occurred_at"`
}

func (a api) paymentReceived(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PaymentID string         `json:"payment_id"`
		ShopID    string         `json:"shop_id"`
		Provider  string         `json:"provider"`
		Currency  string         `json:"currency"`
		Amount    ledger.Amount  `json:"amount"`
		Fee       *ledger.Amount `json:"fee"`
		happened
	}
	if !readJSON(w, r, &in) {
		return
	}
	note(r, "payment_id", in.PaymentID)
	if in.Fee == nil { // không có phí thì phải ghi rõ "0", để quên gửi không thành miễn phí
		writeError(w, http.StatusBadRequest, "invalid_request", "thiếu fee")
		return
	}
	t, err := a.l.PaymentReceived(r.Context(), ledger.Payment{ID: in.PaymentID, ShopID: in.ShopID, Provider: in.Provider,
		Currency: in.Currency, Amount: in.Amount, Fee: *in.Fee, OccurredAt: in.OccurredAt})
	writeTransaction(w, r, t, err)
}

func (a api) releaseShopFunds(w http.ResponseWriter, r *http.Request) {
	var in happened
	if !readJSON(w, r, &in) {
		return
	}
	t, err := a.l.ReleaseShopFunds(r.Context(), r.PathValue("id"), in.OccurredAt)
	writeTransaction(w, r, t, err)
}

func (a api) providerSettled(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SettlementID string         `json:"settlement_id"`
		Provider     string         `json:"provider"`
		Currency     string         `json:"currency"`
		GrossAmount  ledger.Amount  `json:"gross_amount"`
		ProviderFee  *ledger.Amount `json:"provider_fee"`
		happened
	}
	if !readJSON(w, r, &in) {
		return
	}
	note(r, "settlement_id", in.SettlementID)
	if in.ProviderFee == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "thiếu provider_fee")
		return
	}
	t, err := a.l.ProviderSettled(r.Context(), ledger.Settlement{ID: in.SettlementID, Provider: in.Provider,
		Currency: in.Currency, Gross: in.GrossAmount, ProviderFee: *in.ProviderFee, OccurredAt: in.OccurredAt})
	writeTransaction(w, r, t, err)
}

func (a api) startRefund(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RefundID  string `json:"refund_id"`
		PaymentID string `json:"payment_id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	note(r, "refund_id", in.RefundID)
	note(r, "payment_id", in.PaymentID)
	h, err := a.l.StartRefund(r.Context(), in.RefundID, in.PaymentID)
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hold_id": h.ID, "amount": h.Amount, "status": h.Status,
		"customer_amount": h.CustomerAmount}) // gửi khách số này, không phải amount
}

func (a api) refundSucceeded(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PaidFrom ledger.RefundSource `json:"paid_from"`
		happened
	}
	if !readJSON(w, r, &in) {
		return
	}
	t, err := a.l.RefundSucceeded(r.Context(), r.PathValue("id"), in.PaidFrom, in.OccurredAt)
	writeTransaction(w, r, t, err)
}

func (a api) refundFailed(w http.ResponseWriter, r *http.Request) {
	writeReleased(w, r, a.l.RefundFailed(r.Context(), r.PathValue("id")))
}

func (a api) startPayout(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PayoutID string        `json:"payout_id"`
		ShopID   string        `json:"shop_id"`
		Currency string        `json:"currency"`
		Amount   ledger.Amount `json:"amount"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	note(r, "payout_id", in.PayoutID)
	note(r, "shop_id", in.ShopID)
	h, err := a.l.StartPayout(r.Context(), ledger.Payout{ID: in.PayoutID, ShopID: in.ShopID, Currency: in.Currency, Amount: in.Amount})
	writeHold(w, r, h, err)
}

func (a api) payoutSucceeded(w http.ResponseWriter, r *http.Request) {
	var in happened
	if !readJSON(w, r, &in) {
		return
	}
	t, err := a.l.PayoutSucceeded(r.Context(), r.PathValue("id"), in.OccurredAt)
	writeTransaction(w, r, t, err)
}

func (a api) payoutFailed(w http.ResponseWriter, r *http.Request) {
	writeReleased(w, r, a.l.PayoutFailed(r.Context(), r.PathValue("id")))
}

func (a api) shopBalance(w http.ResponseWriter, r *http.Request) {
	b, err := a.l.GetShopBalance(r.Context(), r.PathValue("id"), r.URL.Query().Get("currency"))
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pending": b.Pending, "available": b.Available, "held": b.Held})
}

func (a api) health(w http.ResponseWriter, r *http.Request) {
	if err := a.l.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database_down", "không nối được database")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// readJSON đọc đúng một object JSON. Field lạ thì từ chối, để gõ sai tên field không bị bỏ qua âm thầm.
func readJSON(w http.ResponseWriter, r *http.Request, into any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	err := d.Decode(into)
	if err == nil && d.Decode(&struct{}{}) != io.EOF {
		err = errors.New("thừa dữ liệu sau JSON")
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return false
	}
	return true
}

// writeTransaction trả 201 khi vừa ghi, 200 khi key đã ghi từ trước.
func writeTransaction(w http.ResponseWriter, r *http.Request, t ledger.Transaction, err error) {
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	status := http.StatusCreated
	if t.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"transaction_id": t.ID, "replayed": t.Replayed})
}

// writeHold: bên gọi phải xem status. Chỉ gọi ra ngoài khi status là "holding".
func writeHold(w http.ResponseWriter, r *http.Request, h ledger.Hold, err error) {
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hold_id": h.ID, "amount": h.Amount, "status": h.Status})
}

func writeReleased(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": ledger.HoldReleased})
}

var ledgerErrors = []struct {
	err    error
	status int
	code   string
}{
	{ledger.ErrInvalid, http.StatusBadRequest, "invalid_request"},
	{ledger.ErrPaymentNotFound, http.StatusNotFound, "payment_not_found"},
	{ledger.ErrHoldNotFound, http.StatusNotFound, "hold_not_found"},
	{ledger.ErrAccountNotFound, http.StatusNotFound, "account_not_found"},
	{ledger.ErrInsufficientFunds, http.StatusConflict, "insufficient_funds"},
	{ledger.ErrIdempotencyConflict, http.StatusConflict, "idempotency_conflict"},
	{ledger.ErrAlreadyRefunded, http.StatusConflict, "already_refunded"},
	{ledger.ErrHoldClosed, http.StatusConflict, "hold_closed"},
}

func writeLedgerError(w http.ResponseWriter, r *http.Request, err error) {
	for _, e := range ledgerErrors {
		if errors.Is(err, e.err) {
			writeError(w, e.status, e.code, e.err.Error())
			return
		}
	}
	// Lỗi lạ thì ghi log đầy đủ, còn bên gọi chỉ biết là lỗi hệ thống và gửi lại được với cùng mã.
	slog.ErrorContext(r.Context(), "lỗi ledger", "method", r.Method, "path", r.URL.Path, "error", err)
	writeError(w, http.StatusInternalServerError, "internal", "lỗi hệ thống, gửi lại với cùng mã")
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	if l, ok := w.(*requestLog); ok {
		l.code = code
	}
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("ghi response", "error", err)
	}
}
