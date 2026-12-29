package ledger

import (
	"errors"
	"omnipay/ledger/internal/testdb"
	"sync"
	"testing"
	"time"
)

var noon = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

func newLedger(t *testing.T) *Ledger {
	t.Helper()
	pool := testdb.New(t)
	if err := CreateSchema(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	return New(pool)
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("muốn lỗi %q, nhận được %v", want, err)
	}
}

func openBook(t *testing.T, l *Ledger) Book {
	t.Helper()
	return must[Book](t)(l.OpenBook(t.Context(), "ABC", "nowpayments", "USDT"))
}

func wantBalance(t *testing.T, l *Ledger, name, id string, total, held int64) {
	t.Helper()
	b := must[Balance](t)(l.GetBalance(t.Context(), id))
	if b.Total.Cmp(NewAmount(total)) != 0 || b.Held.Cmp(NewAmount(held)) != 0 ||
		b.Available.Cmp(NewAmount(total-held)) != 0 {
		t.Fatalf("%s: muốn tổng %d, giữ %d; nhận được tổng %s, giữ %s, khả dụng %s",
			name, total, held, b.Total, b.Held, b.Available)
	}
}

func count(t *testing.T, l *Ledger, table string) (n int) {
	t.Helper()
	if err := l.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// tx tạo giao dịch hai dòng: debit một tài khoản, credit tài khoản kia.
func tx(key, debit, credit string, amount int64) NewTransaction {
	return NewTransaction{
		Type: "payment_received", ReferenceType: "payment", ReferenceID: key, Description: "test " + key,
		IdempotencyKey: key, OccurredAt: noon,
		Entries: []Entry{{debit, Debit, NewAmount(amount)}, {credit, Credit, NewAmount(amount)}},
	}
}

// fund cho shop sẵn một số tiền rút được.
func fund(t *testing.T, l *Ledger, b Book, amount int64) {
	t.Helper()
	must[Transaction](t)(l.Post(t.Context(), tx("fund", b.HeldByProvider, b.ShopAvailable, amount)))
}

// parallel chạy fn n lần cùng lúc và trả về lỗi của từng lần.
func parallel(n int, fn func(i int) error) []error {
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			errs[i] = fn(i)
		})
	}
	close(start)
	wg.Wait()
	return errs
}

// wantBooksOK tự tính lại sổ bằng SQL, không dựa vào CheckBooks của bạn.
func wantBooksOK(t *testing.T, l *Ledger) {
	t.Helper()
	var wrong int
	err := l.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM accounts a JOIN account_balances b ON b.account_id = a.id
		WHERE b.total_amount <> coalesce((SELECT sum(CASE WHEN e.direction = a.increases_on THEN e.amount ELSE -e.amount END)
		                                  FROM ledger_entries e WHERE e.account_id = a.id AND e.slot = b.slot), 0)
		   OR b.held_amount <> coalesce((SELECT sum(amount) FROM holds h WHERE h.account_id = a.id AND status = 'holding'), 0)
		   OR b.total_amount <> coalesce((SELECT balance_after FROM ledger_entries e WHERE e.account_id = a.id AND e.slot = b.slot
		                                  ORDER BY id DESC LIMIT 1), 0)`).Scan(&wrong)
	if err != nil {
		t.Fatal(err)
	}
	if wrong != 0 {
		t.Fatalf("%d tài khoản có số dư lệch với các dòng trong sổ", wrong)
	}
}
