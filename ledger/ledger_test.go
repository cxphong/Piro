package ledger

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ---------- Việc 1: mở tài khoản, đọc số dư ----------

func shopAccount() NewAccount {
	return NewAccount{"Shop ABC: rút được", ShopAvailable, OwnerShop, "ABC", "", "USDT"}
}

func TestTask01_NewAccountHasZeroBalance(t *testing.T) {
	l := newLedger(t)
	acc := must[Account](t)(l.OpenAccount(t.Context(), shopAccount()))
	wantBalance(t, l, "tài khoản mới", acc.ID, 0, 0)
}

func TestTask01_OpenTwiceReturnsSameAccount(t *testing.T) {
	l := newLedger(t)
	for _, in := range []NewAccount{shopAccount(), {"NOW giữ", HeldByProvider, OwnerPlatform, PlatformID, "nowpayments", "USDT"}} {
		a := must[Account](t)(l.OpenAccount(t.Context(), in))
		b := must[Account](t)(l.OpenAccount(t.Context(), in))
		if a.ID == "" || a.ID != b.ID {
			t.Fatalf("mở trùng phải ra cùng tài khoản: %q và %q", a.ID, b.ID)
		}
	}
	other := shopAccount()
	other.OwnerID = "XYZ"
	must[Account](t)(l.OpenAccount(t.Context(), other))
	if n := count(t, l, "accounts"); n != 3 {
		t.Fatalf("muốn 3 tài khoản, có %d", n)
	}
}

func TestTask01_OpenConcurrently(t *testing.T) {
	l := newLedger(t)
	for i, err := range parallel(20, func(int) error {
		_, err := l.OpenAccount(t.Context(), shopAccount())
		return err
	}) {
		if err != nil {
			t.Fatalf("lần %d: %v", i, err)
		}
	}
	if a, b := count(t, l, "accounts"), count(t, l, "account_balances"); a != 1 || b != 1 {
		t.Fatalf("muốn 1 tài khoản và 1 dòng số dư, có %d và %d", a, b)
	}
}

func TestTask01_Errors(t *testing.T) {
	l := newLedger(t)
	bad := shopAccount()
	bad.OwnerType, bad.OwnerID = OwnerPlatform, PlatformID
	_, err := l.OpenAccount(t.Context(), bad)
	wantErr(t, err, ErrInvalid)
	_, err = l.GetBalance(t.Context(), "00000000-0000-0000-0000-000000000001")
	wantErr(t, err, ErrAccountNotFound)
}

// ---------- Việc 2: ghi một giao dịch ----------

func TestTask02_PostUpdatesBalances(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	in := tx("k1", b.HeldByProvider, b.ShopPending, 100)
	in.Entries = []Entry{
		{b.HeldByProvider, Debit, NewAmount(100)},
		{b.ShopPending, Credit, NewAmount(98)},
		{b.OurFeeEarned, Credit, NewAmount(2)},
	}
	must[Transaction](t)(l.Post(t.Context(), in))
	must[Transaction](t)(l.Post(t.Context(), tx("k2", b.ShopPending, b.HeldByProvider, 30)))
	wantBalance(t, l, "held_by_provider", b.HeldByProvider, 70, 0)
	wantBalance(t, l, "shop_pending", b.ShopPending, 68, 0)
	wantBalance(t, l, "our_fee_earned", b.OurFeeEarned, 2, 0)
	wantBooksOK(t, l)
}

func TestTask02_SameAccountTwice(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	in := tx("k1", b.HeldByProvider, b.ShopPending, 100)
	in.Entries = []Entry{
		{b.HeldByProvider, Debit, NewAmount(100)},
		{b.ShopPending, Credit, NewAmount(60)},
		{b.ShopPending, Credit, NewAmount(40)},
	}
	must[Transaction](t)(l.Post(t.Context(), in))
	wantBalance(t, l, "shop_pending", b.ShopPending, 100, 0)
	wantBooksOK(t, l)
}

func TestTask02_BigAmount(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	big := must[Amount](t)(ParseAmount("1000000000000000000000000000001"))
	in := tx("k1", b.HeldByProvider, b.ShopPending, 1)
	in.Entries[0].Amount, in.Entries[1].Amount = big, big
	must[Transaction](t)(l.Post(t.Context(), in))
	if got := must[Balance](t)(l.GetBalance(t.Context(), b.ShopPending)); got.Total.Cmp(big) != 0 {
		t.Fatalf("muốn %s, nhận được %s", big, got.Total)
	}
}

func TestTask02_RejectedLeavesNothing(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	unbalanced := tx("k1", b.HeldByProvider, b.ShopPending, 100)
	unbalanced.Entries[1].Amount = NewAmount(98)
	oneLine := tx("k1", b.HeldByProvider, b.ShopPending, 100)
	oneLine.Entries = oneLine.Entries[:1]
	vnd := must[Account](t)(l.OpenAccount(t.Context(), NewAccount{"Ví VND", OurWallet, OwnerPlatform, PlatformID, "", "VND"}))

	for name, c := range map[string]struct {
		in   NewTransaction
		want error
	}{
		"debit khác credit":         {unbalanced, ErrUnbalanced},
		"khác loại tiền":            {tx("k1", vnd.ID, b.ShopPending, 100), ErrUnbalanced},
		"một dòng":                  {oneLine, ErrInvalid},
		"số tiền 0":                 {tx("k1", b.HeldByProvider, b.ShopPending, 0), ErrInvalid},
		"không có tài khoản":        {tx("k1", b.HeldByProvider, "00000000-0000-0000-0000-000000000001", 5), ErrAccountNotFound},
		"shop không đủ tiền":        {tx("k1", b.ShopAvailable, b.HeldByProvider, 5), ErrInsufficientFunds},
		"ví của mình không đủ tiền": {tx("k1", b.HeldByProvider, b.OurWallet, 5), ErrInsufficientFunds},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := l.Post(t.Context(), c.in)
			wantErr(t, err, c.want)
			if a, b := count(t, l, "ledger_transactions"), count(t, l, "ledger_entries"); a+b != 0 {
				t.Fatalf("bị từ chối mà vẫn còn %d giao dịch, %d dòng", a, b)
			}
		})
	}
	wantBooksOK(t, l)
}

func TestTask02_ProviderAccountCanGoNegative(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	must[Transaction](t)(l.Post(t.Context(), tx("k1", b.OurWallet, b.HeldByProvider, 10)))
	wantBalance(t, l, "held_by_provider", b.HeldByProvider, -10, 0)
}

// ---------- Việc 3: chống ghi trùng ----------

func TestTask03_SameKeyPostsOnce(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	first := must[Transaction](t)(l.Post(t.Context(), tx("payment:123:finished", b.HeldByProvider, b.ShopPending, 100)))
	again := tx("payment:123:finished", b.HeldByProvider, b.ShopPending, 100)
	again.OccurredAt = noon.Add(time.Hour)
	second := must[Transaction](t)(l.Post(t.Context(), again))
	if first.Replayed || !second.Replayed || first.ID != second.ID {
		t.Fatalf("lần hai phải trả lại giao dịch cũ: %+v rồi %+v", first, second)
	}
	wantBalance(t, l, "shop_pending", b.ShopPending, 100, 0)
}

func TestTask03_FiftyAtOnce(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	for i, err := range parallel(50, func(int) error {
		_, err := l.Post(t.Context(), tx("payment:123:finished", b.HeldByProvider, b.ShopPending, 100))
		return err
	}) {
		if err != nil {
			t.Fatalf("lần %d: %v", i, err)
		}
	}
	if n := count(t, l, "ledger_transactions"); n != 1 {
		t.Fatalf("gửi 50 lần phải ghi 1 giao dịch, có %d", n)
	}
	wantBalance(t, l, "shop_pending", b.ShopPending, 100, 0)
}

func TestTask03_SameKeyDifferentContent(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	must[Transaction](t)(l.Post(t.Context(), tx("k1", b.HeldByProvider, b.ShopPending, 100)))
	_, err := l.Post(t.Context(), tx("k1", b.HeldByProvider, b.ShopPending, 200))
	wantErr(t, err, ErrIdempotencyConflict)
	wantBalance(t, l, "shop_pending", b.ShopPending, 100, 0)
}

// ---------- Việc 4: thu tiền, tiền về, mở tiền ----------

var order123 = Payment{ID: "123", ShopID: "ABC", Provider: "nowpayments", Currency: "USDT",
	Amount: NewAmount(100), Fee: NewAmount(2), OccurredAt: noon}

func testBook() Book {
	return Book{"held_by_provider", "our_wallet", "provider_fee_paid", "our_fee_earned", "shop_pending", "shop_available"}
}

// wantEntries so kết quả với các câu như "debit our_wallet 99", không kể thứ tự.
func wantEntries(t *testing.T, got []Entry, err error, want ...string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]int{}
	for _, w := range want {
		left[w]++
	}
	for _, e := range got {
		left[fmt.Sprintf("%s %s %s", e.Direction, e.AccountID, e.Amount)]--
	}
	for k, n := range left {
		if n != 0 {
			t.Errorf("%q: thiếu hoặc thừa (%+d)", k, n)
		}
	}
}

func TestTask04_Rules(t *testing.T) {
	b, n := testBook(), NewAmount
	got, err := paymentReceived(b, n(100), n(2))
	wantEntries(t, got, err, "debit held_by_provider 100", "credit shop_pending 98", "credit our_fee_earned 2")
	got, err = paymentReceived(b, n(100), n(0))
	wantEntries(t, got, err, "debit held_by_provider 100", "credit shop_pending 100")
	got, err = providerSettled(b, n(100), n(1))
	wantEntries(t, got, err, "debit our_wallet 99", "debit provider_fee_paid 1", "credit held_by_provider 100")
	got, err = shopFundsReleased(b, n(98))
	wantEntries(t, got, err, "debit shop_pending 98", "credit shop_available 98")
	for _, fee := range []int64{-1, 100, 101} {
		_, err := paymentReceived(b, n(100), n(fee))
		wantErr(t, err, ErrInvalid)
	}
}

// receive đưa đơn 123 qua các bước: khách trả, và nếu settled thì tiền về ví, mở cho shop.
func receive(t *testing.T, l *Ledger, settled bool) Book {
	t.Helper()
	must[Transaction](t)(l.PaymentReceived(t.Context(), order123))
	if settled {
		must[Transaction](t)(l.ProviderSettled(t.Context(), Settlement{ID: "7", Provider: "nowpayments",
			Currency: "USDT", Gross: NewAmount(100), ProviderFee: NewAmount(1), OccurredAt: noon}))
		must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon))
	}
	return openBook(t, l)
}

func TestTask04_MoneyIn(t *testing.T) {
	l := newLedger(t)
	b := receive(t, l, false)
	wantBalance(t, l, "held_by_provider", b.HeldByProvider, 100, 0)
	wantBalance(t, l, "shop_pending", b.ShopPending, 98, 0)
	wantBalance(t, l, "our_fee_earned", b.OurFeeEarned, 2, 0)

	receive(t, l, true) // lần này gửi lại cả bước đầu, sổ không được ghi hai lần
	wantBalance(t, l, "held_by_provider", b.HeldByProvider, 0, 0)
	wantBalance(t, l, "our_wallet", b.OurWallet, 99, 0)
	wantBalance(t, l, "provider_fee_paid", b.ProviderFeePaid, 1, 0)
	wantBalance(t, l, "shop_pending", b.ShopPending, 0, 0)
	wantBalance(t, l, "shop_available", b.ShopAvailable, 98, 0)
	wantBalance(t, l, "our_fee_earned", b.OurFeeEarned, 2, 0)
	if n := count(t, l, "ledger_transactions"); n != 3 {
		t.Fatalf("muốn 3 giao dịch, có %d", n)
	}
	wantBooksOK(t, l)
}

// ---------- Việc 5: bút toán đảo ----------

func TestTask05_ReverseRestoresBalances(t *testing.T) {
	l := newLedger(t)
	orig := must[Transaction](t)(l.PaymentReceived(t.Context(), order123))
	b := openBook(t, l)
	rev := must[Transaction](t)(l.Reverse(t.Context(), orig.ID, "fix-1", "ghi nhầm shop"))
	for _, id := range []string{b.HeldByProvider, b.ShopPending, b.OurFeeEarned} {
		wantBalance(t, l, "sau khi đảo", id, 0, 0)
	}
	if n := count(t, l, "ledger_entries"); n != 6 {
		t.Fatalf("giao dịch gốc phải còn nguyên: muốn 6 dòng, có %d", n)
	}
	again := must[Transaction](t)(l.Reverse(t.Context(), orig.ID, "fix-1", "ghi nhầm shop"))
	if !again.Replayed || again.ID != rev.ID {
		t.Fatalf("cùng key phải trả lại kết quả cũ: %+v", again)
	}
	_, err := l.Reverse(t.Context(), orig.ID, "fix-2", "đảo lần nữa")
	wantErr(t, err, ErrAlreadyReversed)
	_, err = l.Reverse(t.Context(), "00000000-0000-0000-0000-000000000001", "fix-3", "")
	wantErr(t, err, ErrTransactionNotFound)
	wantBooksOK(t, l)
}

func TestTask05_CannotReverseMoneyAlreadyGone(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	in := must[Transaction](t)(l.Post(t.Context(), tx("in", b.HeldByProvider, b.ShopAvailable, 100)))
	must[Transaction](t)(l.Post(t.Context(), tx("out", b.ShopAvailable, b.HeldByProvider, 60)))
	_, err := l.Reverse(t.Context(), in.ID, "fix", "")
	wantErr(t, err, ErrInsufficientFunds)
	wantBalance(t, l, "shop_available", b.ShopAvailable, 40, 0)
}

// ---------- Việc 6: test ngẫu nhiên, kiểm tra sổ, số dư theo ngày ----------

func TestTask06_RandomTransactions(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	ids := []string{b.HeldByProvider, b.OurWallet, b.ProviderFeePaid, b.OurFeeEarned, b.ShopPending, b.ShopAvailable}
	total := 10000
	if testing.Short() {
		total = 500
	}
	r := rand.New(rand.NewPCG(1, 42)) // seed cố định để lỗi lặp lại được
	for i := range total {
		d := r.IntN(len(ids))
		c := (d + 1 + r.IntN(len(ids)-1)) % len(ids)
		_, err := l.Post(t.Context(), tx(fmt.Sprintf("r:%d", i), ids[d], ids[c], 1+r.Int64N(1000)))
		if err != nil && !errors.Is(err, ErrInsufficientFunds) {
			t.Fatalf("giao dịch %d: %v", i, err)
		}
	}
	if n := count(t, l, "ledger_transactions"); n < total/4 {
		t.Fatalf("chỉ ghi được %d trên %d giao dịch, có gì đó sai", n, total)
	}
	wantBooksOK(t, l)
	if bad := must[[]string](t)(l.CheckBooks(t.Context())); len(bad) != 0 {
		t.Fatalf("sổ đúng mà CheckBooks báo lệch: %v", bad)
	}
}

func TestTask06_CheckBooksFindsTampering(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	fund(t, l, b, 100)
	for _, sql := range []string{
		"UPDATE account_balances SET total_amount = 150 WHERE account_id = $1::uuid",
		"UPDATE account_balances SET total_amount = 100, held_amount = 7 WHERE account_id = $1::uuid",
	} {
		if _, err := l.pool.Exec(t.Context(), sql, b.ShopAvailable); err != nil {
			t.Fatal(err)
		}
		if bad := must[[]string](t)(l.CheckBooks(t.Context())); len(bad) != 1 {
			t.Fatalf("muốn đúng 1 chỗ lệch, nhận được %v", bad)
		}
	}
}

func TestTask06_BalanceAt(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	fund(t, l, b, 100)
	next := tx("next", b.ShopAvailable, b.HeldByProvider, 30)
	next.OccurredAt = noon.Add(24 * time.Hour)
	must[Transaction](t)(l.Post(t.Context(), next))
	for _, c := range []struct {
		at   time.Time
		want int64
	}{{noon.Add(-time.Second), 0}, {noon, 100}, {noon.Add(23 * time.Hour), 100}, {noon.Add(24 * time.Hour), 70}} {
		got := must[Amount](t)(l.BalanceAt(t.Context(), b.ShopAvailable, c.at))
		if got.Cmp(NewAmount(c.want)) != 0 {
			t.Errorf("lúc %s: muốn %d, nhận được %s", c.at, c.want, got)
		}
	}
	_, err := l.BalanceAt(t.Context(), "00000000-0000-0000-0000-000000000001", noon)
	wantErr(t, err, ErrAccountNotFound)
}

// ---------- Việc 8: giữ tiền, nhả tiền ----------

func hold(key, account string, amount int64) NewHold {
	return NewHold{AccountID: account, Amount: NewAmount(amount), Reason: "payout", ReferenceID: key, IdempotencyKey: key}
}

func TestTask08_HoldAndRelease(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	fund(t, l, b, 98)
	h := must[Hold](t)(l.PlaceHold(t.Context(), hold("h1", b.ShopAvailable, 98)))
	wantBalance(t, l, "shop_available", b.ShopAvailable, 98, 98)

	_, err := l.PlaceHold(t.Context(), hold("h2", b.ShopAvailable, 1))
	wantErr(t, err, ErrInsufficientFunds)
	_, err = l.Post(t.Context(), tx("spend", b.ShopAvailable, b.HeldByProvider, 1))
	wantErr(t, err, ErrInsufficientFunds)
	if n := count(t, l, "holds"); n != 1 {
		t.Fatalf("muốn 1 khoản giữ, có %d", n)
	}

	for range 2 { // nhả lần hai không được cộng tiền thêm
		if err := l.ReleaseHold(t.Context(), h.ID); err != nil {
			t.Fatal(err)
		}
		wantBalance(t, l, "shop_available", b.ShopAvailable, 98, 0)
	}
	wantBooksOK(t, l)
}

func TestTask08_HoldIsIdempotent(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	fund(t, l, b, 100)
	a := must[Hold](t)(l.PlaceHold(t.Context(), hold("h1", b.ShopAvailable, 40)))
	again := must[Hold](t)(l.PlaceHold(t.Context(), hold("h1", b.ShopAvailable, 40)))
	if a.ID == "" || a.ID != again.ID {
		t.Fatalf("cùng key phải ra cùng khoản giữ: %q và %q", a.ID, again.ID)
	}
	_, err := l.PlaceHold(t.Context(), hold("h1", b.ShopAvailable, 50))
	wantErr(t, err, ErrIdempotencyConflict)
	_, err = l.PlaceHold(t.Context(), hold("h2", b.ShopAvailable, 0))
	wantErr(t, err, ErrInvalid)
	wantErr(t, l.ReleaseHold(t.Context(), "00000000-0000-0000-0000-000000000001"), ErrHoldNotFound)
	wantBalance(t, l, "shop_available", b.ShopAvailable, 100, 40)
}

// ---------- Việc 9: chốt khoản giữ thành giao dịch ----------

func TestTask09_CompleteOnce(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	fund(t, l, b, 100)
	h := must[Hold](t)(l.PlaceHold(t.Context(), hold("h1", b.ShopAvailable, 98)))
	out := tx("payout:8:succeeded", b.ShopAvailable, b.HeldByProvider, 98)

	wrong := tx("payout:8:succeeded", b.ShopAvailable, b.HeldByProvider, 97)
	_, err := l.CompleteHold(t.Context(), h.ID, wrong)
	wantErr(t, err, ErrInvalid)
	wantBalance(t, l, "shop_available", b.ShopAvailable, 100, 98)

	for i, err := range parallel(10, func(int) error {
		_, err := l.CompleteHold(t.Context(), h.ID, out)
		return err
	}) {
		if err != nil {
			t.Fatalf("lần %d: %v", i, err)
		}
	}
	wantBalance(t, l, "shop_available", b.ShopAvailable, 2, 0)
	if n := count(t, l, "ledger_transactions"); n != 2 { // fund và payout
		t.Fatalf("chốt 10 lần phải ghi 1 giao dịch, tổng có %d", n)
	}
	wantErr(t, l.ReleaseHold(t.Context(), h.ID), ErrHoldClosed)
	_, err = l.CompleteHold(t.Context(), h.ID, tx("payout:9:succeeded", b.ShopAvailable, b.HeldByProvider, 98))
	wantErr(t, err, ErrHoldClosed)
	wantBooksOK(t, l)
}

func TestTask09_CannotCompleteReleased(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	fund(t, l, b, 100)
	h := must[Hold](t)(l.PlaceHold(t.Context(), hold("h1", b.ShopAvailable, 98)))
	if err := l.ReleaseHold(t.Context(), h.ID); err != nil {
		t.Fatal(err)
	}
	_, err := l.CompleteHold(t.Context(), h.ID, tx("k", b.ShopAvailable, b.HeldByProvider, 98))
	wantErr(t, err, ErrHoldClosed)
	wantBalance(t, l, "shop_available", b.ShopAvailable, 100, 0)
}

func TestTask09_KeyAlreadyPostedWithoutHold(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	fund(t, l, b, 100)
	h := must[Hold](t)(l.PlaceHold(t.Context(), hold("h1", b.ShopAvailable, 40)))
	out := tx("k", b.ShopAvailable, b.HeldByProvider, 40)
	must[Transaction](t)(l.Post(t.Context(), out))
	_, err := l.CompleteHold(t.Context(), h.ID, out)
	wantErr(t, err, ErrIdempotencyConflict)
	wantBalance(t, l, "shop_available", b.ShopAvailable, 60, 40)
}

// ---------- Việc 10: nhiều request cùng lúc ----------

func TestTask10_HundredHoldsAtOnce(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	fund(t, l, b, 100)
	ok := 0
	for i, err := range parallel(100, func(i int) error {
		_, err := l.PlaceHold(t.Context(), hold(fmt.Sprintf("h%d", i), b.ShopAvailable, 10))
		return err
	}) {
		if err == nil {
			ok++
		} else if !errors.Is(err, ErrInsufficientFunds) {
			t.Fatalf("lần %d: %v", i, err)
		}
	}
	if ok != 10 {
		t.Fatalf("có 100, giữ 10 mỗi lần: muốn đúng 10 lần được, có %d", ok)
	}
	wantBalance(t, l, "shop_available", b.ShopAvailable, 100, 100)
	wantBooksOK(t, l)
}

func TestTask10_OppositeTransfers(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	fund(t, l, b, 1_000_000)
	must[Transaction](t)(l.Post(t.Context(), tx("fund2", b.HeldByProvider, b.ShopPending, 1_000_000)))
	const n = 200
	for i, err := range parallel(n, func(i int) error {
		in := tx(fmt.Sprintf("t%d", i), b.ShopAvailable, b.ShopPending, 5)
		if i%2 == 1 {
			in = tx(fmt.Sprintf("t%d", i), b.ShopPending, b.ShopAvailable, 5)
		}
		_, err := l.Post(t.Context(), in)
		return err
	}) {
		if err != nil {
			t.Fatalf("lần %d: %v", i, err)
		}
	}
	if got := count(t, l, "ledger_transactions"); got != n+2 {
		t.Fatalf("muốn %d giao dịch, có %d", n+2, got)
	}
	wantBalance(t, l, "shop_available", b.ShopAvailable, 1_000_000, 0)
	wantBooksOK(t, l)
}

// ---------- Việc 11: chạy lại khi deadlock ----------

func TestTask11_RetryOnDeadlock(t *testing.T) {
	l := newLedger(t)
	deadlock := &pgconn.PgError{Code: "40P01"}
	calls := 0
	err := l.inTx(t.Context(), func(tx pgx.Tx) error {
		calls++
		_, err := tx.Exec(t.Context(), `INSERT INTO accounts (id, name, account_type, owner_type, owner_id, increases_on, currency)
			VALUES (gen_random_uuid(), 'x', 'our_wallet', 'platform', 'omnipay', 'debit', 'C' || $1::text)`, fmt.Sprint(calls))
		if err != nil {
			return err
		}
		if calls < 3 {
			return fmt.Errorf("bọc lại: %w", deadlock)
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("muốn thành công ở lần 3, nhận được lần %d, lỗi %v", calls, err)
	}
	if n := count(t, l, "accounts"); n != 1 {
		t.Fatalf("hai lần hỏng phải bị hủy hết, còn %d dòng", n)
	}

	calls = 0
	err = l.inTx(t.Context(), func(pgx.Tx) error { calls++; return deadlock })
	if pgCode(err) != "40P01" || calls < 2 || calls > 10 {
		t.Fatalf("deadlock mãi thì phải dừng và trả lỗi: %d lần, lỗi %v", calls, err)
	}
}

func TestTask11_OtherErrorsAreNotRetried(t *testing.T) {
	l := newLedger(t)
	calls := 0
	err := l.inTx(t.Context(), func(pgx.Tx) error { calls++; return ErrInsufficientFunds })
	wantErr(t, err, ErrInsufficientFunds)
	if calls != 1 {
		t.Fatalf("lỗi nghiệp vụ chỉ chạy 1 lần, đã chạy %d", calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	calls = 0
	err = l.inTx(ctx, func(pgx.Tx) error { calls++; cancel(); return &pgconn.PgError{Code: "40P01"} })
	if err == nil || calls != 1 {
		t.Fatalf("ctx đã hủy thì phải dừng: %d lần, lỗi %v", calls, err)
	}
}

// ---------- Việc 12: hoàn tiền ----------

func TestTask12_Rule(t *testing.T) {
	got, err := refundCompleted(testBook(), "shop_pending", "held_by_provider", NewAmount(100), NewAmount(2))
	wantEntries(t, got, err, "debit shop_pending 98", "debit our_fee_earned 2", "credit held_by_provider 100")
}

// Tiền đã về ví và đã mở cho shop, mình tự gửi 100 cho khách: ví giảm 100, nhà cung cấp không dính vào.
func TestTask12_RefundFromWallet(t *testing.T) {
	l := newLedger(t)
	b := receive(t, l, true)
	other := order123 // cần thêm tiền, vì ví chỉ có 99 sau khi trừ phí nhà cung cấp
	other.ID = "124"
	must[Transaction](t)(l.PaymentReceived(t.Context(), other))
	must[Transaction](t)(l.ProviderSettled(t.Context(), Settlement{ID: "s124", Provider: "nowpayments", Currency: "USDT",
		Gross: NewAmount(100), OccurredAt: noon}))
	wantBalance(t, l, "our_wallet", b.OurWallet, 199, 0)

	must[Hold](t)(l.StartRefund(t.Context(), "55", "123"))
	_, err := l.RefundSucceeded(t.Context(), "55", "", noon) // quên nói tiền đi từ đâu thì không đoán
	wantErr(t, err, ErrInvalid)

	// Đã gửi 100 mà chưa ghi sổ: ví thật ít hơn sổ đúng 100, đó là chờ
	wantDiff(t, l, day(SourceWallet, amountPtr(99), row("settlement", "7", 99), row("settlement", "s124", 100)), 2, "CHỜ balance wallet")

	must[Transaction](t)(l.RefundSucceeded(t.Context(), "55", RefundFromWallet, noon))
	_, err = l.RefundSucceeded(t.Context(), "55", RefundFromProvider, noon) // cùng mã, nói khác đi
	wantErr(t, err, ErrIdempotencyConflict)

	wantBalance(t, l, "our_wallet", b.OurWallet, 99, 0)
	wantBalance(t, l, "held_by_provider", b.HeldByProvider, 0, 0)
	wantDiff(t, l, day(SourceWallet, amountPtr(99), row("settlement", "7", 99), row("settlement", "s124", 100), row("refund", "55", 100)), 3)
	wantBooksOK(t, l)
}

func TestTask12_RefundBeforeRelease(t *testing.T) {
	l := newLedger(t)
	b := receive(t, l, false)
	other := order123 // đơn khác của cùng shop, để chắc không lấy nhầm tiền của nó
	other.ID = "124"
	must[Transaction](t)(l.PaymentReceived(t.Context(), other))

	must[Hold](t)(l.StartRefund(t.Context(), "55", "123"))
	wantBalance(t, l, "shop_pending", b.ShopPending, 196, 98)
	for range 2 { // tin "đã hoàn" đến hai lần
		_, err := l.ReleaseShopFunds(t.Context(), "123", noon) // đang hoàn hay hoàn xong đều không được mở
		wantErr(t, err, ErrAlreadyRefunded)
		must[Transaction](t)(l.RefundSucceeded(t.Context(), "55", RefundFromProvider, noon))
	}
	wantBalance(t, l, "shop_pending", b.ShopPending, 98, 0)
	wantBalance(t, l, "our_fee_earned", b.OurFeeEarned, 2, 0)
	wantBalance(t, l, "held_by_provider", b.HeldByProvider, 100, 0)
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "124", noon))
	wantBooksOK(t, l)
}

func TestTask12_RefundAfterRelease(t *testing.T) {
	l := newLedger(t)
	b := receive(t, l, true)
	must[Hold](t)(l.StartRefund(t.Context(), "55", "123"))
	must[Transaction](t)(l.RefundSucceeded(t.Context(), "55", RefundFromProvider, noon))
	wantBalance(t, l, "shop_available", b.ShopAvailable, 0, 0)
	wantBalance(t, l, "our_fee_earned", b.OurFeeEarned, 0, 0)
	wantBalance(t, l, "held_by_provider", b.HeldByProvider, -100, 0) // mình nợ lại nhà cung cấp
	wantBalance(t, l, "our_wallet", b.OurWallet, 99, 0)
	if again := must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon)); !again.Replayed {
		t.Fatal("tin mở tiền gửi lại phải trả kết quả cũ")
	}
	wantBooksOK(t, l)
}

func TestTask12_RefundFailedCanRetry(t *testing.T) {
	l := newLedger(t)
	b := receive(t, l, false)
	h := must[Hold](t)(l.StartRefund(t.Context(), "55", "123"))
	if err := l.RefundFailed(t.Context(), "55"); err != nil {
		t.Fatal(err)
	}
	wantBalance(t, l, "shop_pending", b.ShopPending, 98, 0)
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon))

	old := must[Hold](t)(l.StartRefund(t.Context(), "55", "123")) // gửi lại mã cũ không được giữ tiền lần nữa
	if old.ID != h.ID || old.Status != HoldReleased {
		t.Fatalf("muốn khoản giữ cũ đã nhả, nhận được %+v", old)
	}
	must[Hold](t)(l.StartRefund(t.Context(), "56", "123"))
	wantBalance(t, l, "shop_available", b.ShopAvailable, 98, 98)
	wantBooksOK(t, l)
}

func TestTask12_Errors(t *testing.T) {
	l := newLedger(t)
	b := receive(t, l, true)
	_, err := l.StartRefund(t.Context(), "55", "không có")
	wantErr(t, err, ErrPaymentNotFound)
	_, err = l.ReleaseShopFunds(t.Context(), "không có", noon)
	wantErr(t, err, ErrPaymentNotFound)
	_, err = l.RefundSucceeded(t.Context(), "chưa giữ", RefundFromProvider, noon)
	wantErr(t, err, ErrHoldNotFound)

	must[Transaction](t)(l.Post(t.Context(), tx("rút", b.ShopAvailable, b.OurWallet, 50))) // shop đã rút bớt
	_, err = l.StartRefund(t.Context(), "55", "123")
	wantErr(t, err, ErrInsufficientFunds)

	other := order123
	other.ID = "124"
	orig := must[Transaction](t)(l.PaymentReceived(t.Context(), other))
	must[Transaction](t)(l.Reverse(t.Context(), orig.ID, "fix", "ghi nhầm"))
	_, err = l.StartRefund(t.Context(), "57", "124")
	wantErr(t, err, ErrPaymentNotFound)
}

// Shop có tiền của 20 đơn khác, nên nếu không chặn thì hoàn lần hai sẽ lấy tiền của đơn khác.
func TestTask12_OnePaymentRefundedOnce(t *testing.T) {
	l := newLedger(t)
	b := receive(t, l, false)
	for i := range 20 {
		p := order123
		p.ID = fmt.Sprintf("other-%d", i)
		must[Transaction](t)(l.PaymentReceived(t.Context(), p))
	}
	ok := 0
	for i, err := range parallel(20, func(i int) error {
		_, err := l.StartRefund(t.Context(), fmt.Sprintf("r%d", i), "123")
		return err
	}) {
		if err == nil {
			ok++
		} else if !errors.Is(err, ErrAlreadyRefunded) {
			t.Fatalf("lần %d: %v", i, err)
		}
	}
	if ok != 1 {
		t.Fatalf("20 mã hoàn cho một đơn: muốn đúng 1 lần được, có %d", ok)
	}
	wantBalance(t, l, "shop_pending", b.ShopPending, 98*21, 98)
}

// Hoàn và mở tiền chạy cùng lúc trên từng đơn. Bên nào tới trước cũng được, miễn không lấy tiền của đơn khác.
func TestTask12_RefundRacesRelease(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	const n = 30
	id := func(i int) string { return fmt.Sprintf("p%d", i) }
	for i := range n {
		p := order123
		p.ID = id(i)
		must[Transaction](t)(l.PaymentReceived(t.Context(), p))
	}
	for i, err := range parallel(2*n, func(i int) error {
		if i%2 == 0 {
			_, err := l.StartRefund(t.Context(), "r-"+id(i/2), id(i/2))
			return err
		}
		_, err := l.ReleaseShopFunds(t.Context(), id(i/2), noon)
		if errors.Is(err, ErrAlreadyRefunded) {
			return nil
		}
		return err
	}) {
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	for i := range n {
		must[Transaction](t)(l.RefundSucceeded(t.Context(), "r-"+id(i), RefundFromProvider, noon))
	}
	wantBalance(t, l, "shop_pending", b.ShopPending, 0, 0)
	wantBalance(t, l, "shop_available", b.ShopAvailable, 0, 0)
	wantBalance(t, l, "our_fee_earned", b.OurFeeEarned, 0, 0)
	wantBooksOK(t, l)
}

// ---------- Việc 13: trả tiền cho shop ----------

var payout8 = Payout{ID: "8", ShopID: "ABC", Currency: "USDT", Amount: NewAmount(98)}

func TestTask13_PayoutWholeFlow(t *testing.T) {
	got, err := shopPaidOut(testBook(), NewAmount(98))
	wantEntries(t, got, err, "debit shop_available 98", "credit our_wallet 98")

	l := newLedger(t)
	b := receive(t, l, true)
	must[Hold](t)(l.StartPayout(t.Context(), payout8))
	wantBalance(t, l, "shop_available", b.ShopAvailable, 98, 98)
	for range 2 {
		must[Transaction](t)(l.PayoutSucceeded(t.Context(), "8", noon))
	}
	wantBalance(t, l, "shop_available", b.ShopAvailable, 0, 0)
	wantBalance(t, l, "our_wallet", b.OurWallet, 1, 0) // phí thu 2 trừ phí trả 1
	wantBalance(t, l, "our_fee_earned", b.OurFeeEarned, 2, 0)
	wantBalance(t, l, "provider_fee_paid", b.ProviderFeePaid, 1, 0)
	wantBooksOK(t, l)
}

func TestTask13_CannotPayPendingMoney(t *testing.T) {
	l := newLedger(t)
	receive(t, l, false)
	_, err := l.StartPayout(t.Context(), payout8)
	wantErr(t, err, ErrInsufficientFunds)
}

func TestTask13_PayoutFailed(t *testing.T) {
	l := newLedger(t)
	b := receive(t, l, true)
	must[Hold](t)(l.StartPayout(t.Context(), payout8))
	if err := l.PayoutFailed(t.Context(), "8"); err != nil {
		t.Fatal(err)
	}
	wantBalance(t, l, "shop_available", b.ShopAvailable, 98, 0)
	wantBalance(t, l, "our_wallet", b.OurWallet, 99, 0)
}

// Đơn 1 đang giữ khóa thì đơn 2 của shop khác, ở ngăn khác, vẫn ghi được ngay.
func TestTask14_OtherShopsDoNotWait(t *testing.T) {
	l := newLedger(t)
	first, second := "p1", "p2"
	if slotFor(first) == slotFor(second) {
		t.Fatal("hai mã đơn này phải khác ngăn, đổi mã khác")
	}
	pay := func(id, shop string) Payment {
		return Payment{ID: id, ShopID: shop, Provider: "nowpayments", Currency: "USDT",
			Amount: NewAmount(100), Fee: NewAmount(2), OccurredAt: noon}
	}
	b := must[Book](t)(l.OpenBook(t.Context(), "A", "nowpayments", "USDT"))
	must[Book](t)(l.OpenBook(t.Context(), "B", "nowpayments", "USDT"))

	hold, err := l.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(context.Background())
	if _, err := lockBalances(t.Context(), hold, []string{b.HeldByProvider, b.OurFeeEarned, b.ShopPending}, slotFor(first)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := l.PaymentReceived(ctx, pay(second, "B")); err != nil {
		t.Fatalf("đơn của shop khác bị chặn: %v", err)
	}
}

// Hoàn tiền và đảo giao dịch phải trả từng ngăn về 0, không chỉ tổng bằng 0.
func TestTask14_RefundAndReverseUseSameSlot(t *testing.T) {
	l := newLedger(t)
	used := map[int]bool{}
	for i := range 40 {
		id := fmt.Sprintf("p%d", i)
		used[slotFor(id)] = true
		paid := must[Transaction](t)(l.PaymentReceived(t.Context(), Payment{ID: id, ShopID: "ABC", Provider: "nowpayments",
			Currency: "USDT", Amount: NewAmount(100), Fee: NewAmount(2), OccurredAt: noon}))
		if i%2 == 0 {
			must[Transaction](t)(l.Reverse(t.Context(), paid.ID, "fix-"+id, "ghi nhầm"))
			continue
		}
		must[Hold](t)(l.StartRefund(t.Context(), "r"+id, id))
		must[Transaction](t)(l.RefundSucceeded(t.Context(), "r"+id, RefundFromProvider, noon))
	}
	if len(used) < 8 {
		t.Fatalf("40 đơn chỉ rơi vào %d ngăn", len(used))
	}
	var notZero int
	if err := l.pool.QueryRow(t.Context(), `SELECT count(*) FROM account_balances WHERE total_amount <> 0 OR held_amount <> 0`).Scan(&notZero); err != nil {
		t.Fatal(err)
	}
	if notZero != 0 {
		t.Fatalf("%d ngăn khác 0", notZero)
	}
	wantBooksOK(t, l)
}

// Số dư của tài khoản nóng là tổng các ngăn.
func TestTask14_BalanceSumsSlots(t *testing.T) {
	l := newLedger(t)
	for _, err := range parallel(50, func(i int) error {
		_, err := l.PaymentReceived(t.Context(), Payment{ID: fmt.Sprint(i), ShopID: fmt.Sprint(i % 5), Provider: "nowpayments",
			Currency: "USDT", Amount: NewAmount(100), Fee: NewAmount(2), OccurredAt: noon})
		return err
	}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	b := must[Book](t)(l.OpenBook(t.Context(), "0", "nowpayments", "USDT"))
	wantBalance(t, l, "nhà cung cấp giữ", b.HeldByProvider, 5000, 0)
	wantBalance(t, l, "phí mình thu", b.OurFeeEarned, 100, 0)
	wantBalance(t, l, "nợ shop 0", b.ShopPending, 980, 0)
	var slots int
	err := l.pool.QueryRow(t.Context(), `SELECT count(DISTINCT slot) FROM ledger_entries WHERE account_id = $1::uuid`, b.OurFeeEarned).Scan(&slots)
	if err != nil {
		t.Fatal(err)
	}
	if slots < 8 {
		t.Fatalf("50 đơn chỉ rơi vào %d ngăn", slots)
	}
	wantBooksOK(t, l)
}

// Hai ngăn lệch ngược nhau thì tổng vẫn khớp, nhưng CheckBooks phải thấy cả hai.
func TestTask14_CheckBooksPerSlot(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	_, err := l.pool.Exec(t.Context(), `
		UPDATE account_balances SET total_amount = CASE slot WHEN 1 THEN 50 ELSE -50 END
		WHERE account_id = $1::uuid AND slot IN (1, 2)`, b.HeldByProvider)
	if err != nil {
		t.Fatal(err)
	}
	if bad := must[[]string](t)(l.CheckBooks(t.Context())); len(bad) != 2 {
		t.Fatalf("muốn 2 chỗ lệch, nhận được %v", bad)
	}
}

// ---------- Sửa đơn ghi nhầm ----------

// wrong123 là đơn 123 giá 100 nhưng ghi nhầm thành 1000, phí 20.
func wrong123(t *testing.T, l *Ledger) Book {
	t.Helper()
	b := openBook(t, l)
	p := order123
	p.Amount, p.Fee = NewAmount(1000), NewAmount(20)
	must[Transaction](t)(l.PaymentReceived(t.Context(), p))
	return b
}

func fix123(id string) Correction {
	return Correction{ID: id, PaymentID: "123", Amount: NewAmount(100), Fee: NewAmount(2), Reason: "gõ dư số 0"}
}

func TestTask15_CorrectBeforeRelease(t *testing.T) {
	l := newLedger(t)
	b := wrong123(t, l)
	first := must[Transaction](t)(l.CorrectPayment(t.Context(), fix123("fix-1")))
	again := must[Transaction](t)(l.CorrectPayment(t.Context(), fix123("fix-1")))
	if again.ID != first.ID || !again.Replayed {
		t.Fatalf("gửi lại phải trả kết quả cũ, nhận được %+v", again)
	}
	wantBalance(t, l, "nhà cung cấp giữ", b.HeldByProvider, 100, 0)
	wantBalance(t, l, "nợ shop", b.ShopPending, 98, 0)
	wantBalance(t, l, "phí", b.OurFeeEarned, 2, 0)
	if n := count(t, l, "ledger_transactions"); n != 3 {
		t.Fatalf("muốn 3 giao dịch (sai, đúng, đảo), có %d", n)
	}

	// Đơn đã sửa phải đi tiếp được như đơn thường, theo số mới.
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon))
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon))
	wantBalance(t, l, "shop rút được", b.ShopAvailable, 98, 0)
	must[Hold](t)(l.StartRefund(t.Context(), "r1", "123"))
	must[Transaction](t)(l.RefundSucceeded(t.Context(), "r1", RefundFromProvider, noon))
	for name, id := range map[string]string{"nhà cung cấp": b.HeldByProvider, "chưa rút": b.ShopPending, "rút được": b.ShopAvailable, "phí": b.OurFeeEarned} {
		wantBalance(t, l, name, id, 0, 0)
	}
	wantBooksOK(t, l)
}

// Shop đã rút 50, phần còn lại vẫn đủ để trừ phần ghi dư 882.
func TestTask15_CorrectAfterRelease(t *testing.T) {
	l := newLedger(t)
	b := wrong123(t, l)
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon))
	must[Hold](t)(l.StartPayout(t.Context(), Payout{ID: "out", ShopID: "ABC", Currency: "USDT", Amount: NewAmount(50)}))
	must[Transaction](t)(l.CorrectPayment(t.Context(), fix123("fix-1")))
	wantBalance(t, l, "shop rút được", b.ShopAvailable, 98, 50)
	wantBalance(t, l, "chưa rút", b.ShopPending, 0, 0)
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon)) // tin cũ gửi lại
	wantBalance(t, l, "shop rút được", b.ShopAvailable, 98, 50)
	wantBooksOK(t, l)
}

// Shop đã rút mất phần ghi dư thì từ chối và không để lại gì.
func TestTask15_MoneyAlreadyPaidOut(t *testing.T) {
	l := newLedger(t)
	b := wrong123(t, l)
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon))
	must[Hold](t)(l.StartPayout(t.Context(), Payout{ID: "out", ShopID: "ABC", Currency: "USDT", Amount: NewAmount(900)}))
	before := count(t, l, "ledger_transactions")
	_, err := l.CorrectPayment(t.Context(), fix123("fix-1"))
	wantErr(t, err, ErrInsufficientFunds)
	if n := count(t, l, "ledger_transactions"); n != before {
		t.Fatalf("bị từ chối mà vẫn ghi thêm %d giao dịch", n-before)
	}
	wantBalance(t, l, "shop rút được", b.ShopAvailable, 980, 900)
	wantBooksOK(t, l)
}

func TestTask15_CorrectTwice(t *testing.T) {
	l := newLedger(t)
	b := wrong123(t, l)
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon))
	c := fix123("fix-1")
	c.Amount, c.Fee = NewAmount(200), Amount{} // sửa lần đầu vẫn sai, và phí 0
	must[Transaction](t)(l.CorrectPayment(t.Context(), c))
	wantBalance(t, l, "phí", b.OurFeeEarned, 0, 0)
	must[Transaction](t)(l.CorrectPayment(t.Context(), fix123("fix-2")))
	wantBalance(t, l, "nhà cung cấp giữ", b.HeldByProvider, 100, 0)
	wantBalance(t, l, "shop rút được", b.ShopAvailable, 98, 0)
	wantBalance(t, l, "phí", b.OurFeeEarned, 2, 0)
	wantBooksOK(t, l)
}

func TestTask15_Errors(t *testing.T) {
	l := newLedger(t)
	_, err := l.CorrectPayment(t.Context(), fix123("fix-1"))
	wantErr(t, err, ErrPaymentNotFound)
	wrong123(t, l)

	c := fix123("fix-1")
	c.Reason = ""
	_, err = l.CorrectPayment(t.Context(), c)
	wantErr(t, err, ErrInvalid)
	c = fix123("fix-1")
	c.Amount, c.Fee = NewAmount(1000), NewAmount(20)
	_, err = l.CorrectPayment(t.Context(), c)
	wantErr(t, err, ErrInvalid)

	must[Transaction](t)(l.CorrectPayment(t.Context(), fix123("fix-1")))
	c = fix123("fix-1")
	c.Amount = NewAmount(300)
	_, err = l.CorrectPayment(t.Context(), c)
	wantErr(t, err, ErrIdempotencyConflict)

	must[Hold](t)(l.StartRefund(t.Context(), "r1", "123"))
	_, err = l.CorrectPayment(t.Context(), Correction{ID: "fix-2", PaymentID: "123", Amount: NewAmount(90), Fee: NewAmount(2), Reason: "x"})
	wantErr(t, err, ErrAlreadyRefunded)
}

// Sửa, mở tiền và hoàn tiền cùng một đơn đến cùng lúc. Bên nào trước cũng được, sổ phải đúng.
func TestTask15_RacesReleaseAndRefund(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	const n = 20
	id := func(i int) string { return fmt.Sprintf("p%d", i) }
	for i := range n {
		p := order123
		p.ID, p.Amount, p.Fee = id(i), NewAmount(1000), NewAmount(20)
		must[Transaction](t)(l.PaymentReceived(t.Context(), p))
	}
	for i, err := range parallel(4*n, func(i int) error {
		pay := id(i / 4)
		var err error
		switch i % 4 {
		case 0, 1: // cùng một lần sửa gửi hai lần
			c := fix123("fix-1")
			c.PaymentID = pay
			_, err = l.CorrectPayment(t.Context(), c)
		case 2:
			_, err = l.ReleaseShopFunds(t.Context(), pay, noon)
		case 3:
			_, err = l.StartRefund(t.Context(), "r-"+pay, pay)
		}
		if errors.Is(err, ErrAlreadyRefunded) {
			return nil
		}
		return err
	}) {
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	for i := range n {
		must[Transaction](t)(l.RefundSucceeded(t.Context(), "r-"+id(i), RefundFromProvider, noon))
	}
	for name, acc := range map[string]string{"nhà cung cấp": b.HeldByProvider, "chưa rút": b.ShopPending, "rút được": b.ShopAvailable, "phí": b.OurFeeEarned} {
		wantBalance(t, l, name, acc, 0, 0)
	}
	wantBooksOK(t, l)
}

// Đang hoàn dở thì sửa phải đứng chờ, rồi thấy khoản hoàn và từ chối.
func TestTask15_WaitsForRefund(t *testing.T) {
	l := newLedger(t)
	b := wrong123(t, l)
	refund, err := l.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer refund.Rollback(context.Background())
	p, err := lockPayment(t.Context(), refund, "123")
	if err != nil {
		t.Fatal(err)
	}
	must[Hold](t)(placeHold(t.Context(), refund, NewHold{AccountID: p.book.ShopPending, Amount: p.net,
		Reason: "refund", ReferenceID: "r1", PaymentID: "123", IdempotencyKey: refundKey("r1")}))

	done := make(chan error, 1)
	go func() {
		_, err := l.CorrectPayment(t.Context(), fix123("fix-1"))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("phải đứng chờ lần hoàn, nhưng đã xong với lỗi %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := refund.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantErr(t, <-done, ErrAlreadyRefunded)
	wantBalance(t, l, "nợ shop", b.ShopPending, 980, 980)
}

// ---------- Tìm sổ lệch và tiền kẹt ----------

func problemKeys(t *testing.T, l *Ledger, limit Limits) []string {
	t.Helper()
	var keys []string
	for _, p := range must[[]Problem](t)(l.FindProblems(t.Context(), limit)) {
		keys = append(keys, p.Key)
	}
	return keys
}

func TestTask16_FindProblems(t *testing.T) {
	l := newLedger(t)
	b := openBook(t, l)
	pay := func(id string) {
		p := order123
		p.ID = id
		must[Transaction](t)(l.PaymentReceived(t.Context(), p))
	}
	for _, id := range []string{"cho", "da-mo", "da-hoan", "hoan-hong", "da-sua"} {
		pay(id)
	}
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "da-mo", noon))
	must[Hold](t)(l.StartRefund(t.Context(), "r1", "da-hoan"))
	must[Transaction](t)(l.RefundSucceeded(t.Context(), "r1", RefundFromProvider, noon))
	must[Hold](t)(l.StartRefund(t.Context(), "r2", "hoan-hong"))
	if err := l.RefundFailed(t.Context(), "r2"); err != nil {
		t.Fatal(err)
	}
	must[Transaction](t)(l.CorrectPayment(t.Context(), Correction{ID: "f", PaymentID: "da-sua", Amount: NewAmount(50), Fee: NewAmount(1), Reason: "nhầm"}))
	out := must[Hold](t)(l.StartPayout(t.Context(), Payout{ID: "out", ShopID: "ABC", Currency: "USDT", Amount: NewAmount(98)}))

	if got := problemKeys(t, l, Limits{Hold: time.Hour, Payment: time.Hour}); len(got) != 0 {
		t.Fatalf("chưa quá hạn mà đã báo %v", got)
	}
	want := []string{"hold:" + out.ID, "payment:cho", "payment:hoan-hong", "payment:da-sua"}
	if got := problemKeys(t, l, Limits{}); !slices.Equal(got, want) {
		t.Fatalf("muốn %v, nhận được %v", want, got)
	}

	must[Transaction](t)(l.ProviderSettled(t.Context(), Settlement{ID: "s1", Provider: "nowpayments", Currency: "USDT",
		Gross: NewAmount(200), ProviderFee: NewAmount(1), OccurredAt: noon}))
	must[Transaction](t)(l.PayoutSucceeded(t.Context(), "out", noon))
	for _, id := range []string{"cho", "hoan-hong", "da-sua"} {
		must[Transaction](t)(l.ReleaseShopFunds(t.Context(), id, noon))
	}
	if got := problemKeys(t, l, Limits{}); len(got) != 0 {
		t.Fatalf("xong hết rồi mà vẫn báo %v", got)
	}

	if _, err := l.pool.Exec(t.Context(), `UPDATE account_balances SET total_amount = total_amount + 1 WHERE account_id = $1::uuid`, b.OurWallet); err != nil {
		t.Fatal(err)
	}
	if got := problemKeys(t, l, Limits{}); !slices.Equal(got, []string{"books:1"}) {
		t.Fatalf("sổ lệch 1 chỗ mà nhận được %v", got)
	}
}

// ---------- Đối soát ----------

func row(kind, id string, amount int64) ReportRow { return ReportRow{kind, id, NewAmount(amount)} }

// day là kỳ đối soát chứa noon, cách hai đầu kỳ đủ xa.
func day(source string, balance *Amount, rows ...ReportRow) ReconcileInput {
	return ReconcileInput{Source: source, Currency: "USDT", From: noon.Add(-12 * time.Hour), To: noon.Add(12 * time.Hour), Rows: rows, Balance: balance}
}

func amountPtr(n int64) *Amount { a := NewAmount(n); return &a }

// wantDiff so danh sách lệch, viết gọn là "LỆCH payment 123" hoặc "CHỜ payment 123", không kể thứ tự.
func wantDiff(t *testing.T, l *Ledger, in ReconcileInput, matched int, want ...string) ReconcileResult {
	t.Helper()
	res := must[ReconcileResult](t)(l.Reconcile(t.Context(), in))
	var got []string
	for _, d := range res.Differences {
		label := "LỆCH"
		if d.Waiting {
			label = "CHỜ"
		}
		got = append(got, label+" "+d.Kind+" "+d.ID)
	}
	slices.Sort(got)
	slices.Sort(want)
	if res.Matched != matched || !slices.Equal(got, want) {
		t.Fatalf("muốn khớp %d, lệch %q; nhận được khớp %d, %+v", matched, want, res.Matched, res.Differences)
	}
	return res
}

func payAt(t *testing.T, l *Ledger, id string, at time.Time) {
	t.Helper()
	p := order123
	p.ID, p.OccurredAt = id, at
	must[Transaction](t)(l.PaymentReceived(t.Context(), p))
}

// Cả vòng: khách trả, tiền về, trả shop. Hai nguồn đều khớp.
func TestTask17_AllMatch(t *testing.T) {
	l := newLedger(t)
	payAt(t, l, "123", noon)
	payAt(t, l, "124", noon)
	must[Hold](t)(l.StartRefund(t.Context(), "r1", "124"))
	must[Transaction](t)(l.RefundSucceeded(t.Context(), "r1", RefundFromProvider, noon))
	must[Transaction](t)(l.ProviderSettled(t.Context(), Settlement{ID: "s1", Provider: "nowpayments", Currency: "USDT",
		Gross: NewAmount(100), ProviderFee: NewAmount(1), OccurredAt: noon}))
	must[Transaction](t)(l.ReleaseShopFunds(t.Context(), "123", noon))
	must[Hold](t)(l.StartPayout(t.Context(), Payout{ID: "out", ShopID: "ABC", Currency: "USDT", Amount: NewAmount(98)}))

	// Đã gửi 98 nhưng chưa ghi sổ: ví thật còn 1, sổ vẫn 99. Đó là chờ.
	wantDiff(t, l, day(SourceWallet, amountPtr(1), row("settlement", "s1", 99)), 1, "CHỜ balance wallet")
	// Thiếu nhiều hơn phần đang gửi thì là lệch thật. Dư ra cũng vậy.
	wantDiff(t, l, day(SourceWallet, amountPtr(0), row("settlement", "s1", 99)), 1, "LỆCH balance wallet")
	wantDiff(t, l, day(SourceWallet, amountPtr(100), row("settlement", "s1", 99)), 1, "LỆCH balance wallet")

	must[Transaction](t)(l.PayoutSucceeded(t.Context(), "out", noon))
	wantDiff(t, l, day(SourceWallet, amountPtr(1), row("settlement", "s1", 99), row("payout", "out", 98)), 2)
	wantDiff(t, l, day("nowpayments", amountPtr(0), row("payment", "123", 100), row("payment", "124", 100),
		row("refund", "r1", 100), row("settlement", "s1", 100)), 4)
}

func TestTask17_Differences(t *testing.T) {
	l := newLedger(t)
	for _, id := range []string{"khop", "khac-tien", "so-co", "dang-hoan", "hoan-hong", "hai-dong"} {
		payAt(t, l, id, noon)
	}
	payAt(t, l, "sat-gio", noon.Add(12*time.Hour-time.Minute))
	payAt(t, l, "ky-truoc", noon.Add(-48*time.Hour))
	payAt(t, l, "ky-sau", noon.Add(48*time.Hour))
	must[Hold](t)(l.StartRefund(t.Context(), "r-giu", "dang-hoan"))
	must[Hold](t)(l.StartRefund(t.Context(), "r-nha", "hoan-hong"))
	if err := l.RefundFailed(t.Context(), "r-nha"); err != nil {
		t.Fatal(err)
	}
	res := wantDiff(t, l, day("nowpayments", nil,
		row("payment", "khop", 100), row("payment", "khac-tien", 90), row("payment", "la", 100),
		row("payment", "dang-hoan", 100), row("payment", "hoan-hong", 100),
		row("payment", "hai-dong", 100), row("payment", "hai-dong", 100),
		row("payment", "ky-truoc", 100), // báo cáo kỳ này mới có, sổ đã ghi từ trước
		row("refund", "r-giu", 100), row("refund", "r-nha", 100)), 5,
		"LỆCH payment khac-tien", "LỆCH payment la", "LỆCH payment so-co", "LỆCH payment hai-dong",
		"LỆCH refund r-giu", "LỆCH refund r-nha", "CHỜ payment sat-gio")
	for _, d := range res.Differences {
		want := map[string]string{"khac-tien": "sổ ghi 100, bên ngoài 90", "la": "ghi bổ sung", "so-co": "bên ngoài không có",
			"r-giu": "đang giữ tiền", "r-nha": "đã nhả tiền", "hai-dong": "hai dòng", "sat-gio": "Sát giờ"}[d.ID]
		if !strings.Contains(d.Detail, want) {
			t.Errorf("%s: muốn có %q trong %q", d.ID, want, d.Detail)
		}
	}
}

// Nhà cung cấp báo nhầm 1000, sổ ghi theo 1000. So với họ thì khớp, chỉ ví thật mới lộ.
func TestTask17_BothWrongOnlyWalletShows(t *testing.T) {
	l := newLedger(t)
	wrong123(t, l)
	must[Transaction](t)(l.ProviderSettled(t.Context(), Settlement{ID: "s1", Provider: "nowpayments", Currency: "USDT",
		Gross: NewAmount(1000), ProviderFee: NewAmount(10), OccurredAt: noon}))
	wantDiff(t, l, day("nowpayments", amountPtr(0), row("payment", "123", 1000), row("settlement", "s1", 1000)), 2)
	wantDiff(t, l, day(SourceWallet, amountPtr(99), row("settlement", "s1", 99)), 0, "LỆCH settlement s1", "LỆCH balance wallet")
}

// Đơn sửa hôm nay vẫn thuộc kỳ mà khách trả, và so theo số mới.
func TestTask17_CorrectedPayment(t *testing.T) {
	l := newLedger(t)
	wrong123(t, l)
	must[Transaction](t)(l.CorrectPayment(t.Context(), fix123("fix-1")))
	payAt(t, l, "nay", time.Now())
	wantDiff(t, l, day("nowpayments", nil, row("payment", "123", 100)), 1)

	now := day("nowpayments", nil, row("payment", "nay", 100))
	now.From, now.To = time.Now().Add(-6*time.Hour), time.Now().Add(6*time.Hour)
	if noon.After(now.From) && noon.Before(now.To) {
		t.Skip("noon rơi vào kỳ này")
	}
	wantDiff(t, l, now, 1)
}

func TestTask17_Errors(t *testing.T) {
	l := newLedger(t)
	payAt(t, l, "123", noon)
	for name, in := range map[string]ReconcileInput{
		"báo cáo trống":                  day("nowpayments", nil),
		"ví không thấy khách trả":        day(SourceWallet, nil, row("payment", "123", 100)),
		"nhà cung cấp không thấy payout": day("nowpayments", nil, row("payout", "x", 1)),
		"thiếu nguồn":                    day("", nil, row("payment", "123", 100)),
		"kỳ ngược":                       {Source: "nowpayments", Currency: "USDT", From: noon, To: noon, Rows: []ReportRow{row("payment", "123", 100)}},
	} {
		if _, err := l.Reconcile(t.Context(), in); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: muốn ErrInvalid, nhận được %v", name, err)
		}
	}
	_, err := l.Reconcile(t.Context(), day("la-hoac", nil, row("payment", "123", 100)))
	wantErr(t, err, ErrAccountNotFound)
}

func TestTask17_ReadReport(t *testing.T) {
	rows := must[[]ReportRow](t)(ReadReport(strings.NewReader("\ufeffkind,id,amount\npayment,123,100\nrefund,r1,5\n")))
	if len(rows) != 2 || rows[0].Kind != "payment" || rows[0].ID != "123" || rows[0].Amount.Cmp(NewAmount(100)) != 0 {
		t.Fatalf("đọc sai: %+v", rows)
	}
	for _, bad := range []string{"", "kind,id,amount\n", "id,kind,amount\n1,payment,2\n", "kind,id,amount\npayment,1\n",
		"kind,id,amount\npayment,1,1.5\n", "kind,id,amount\npayment,1,-3\n", "kind,id,amount\npayment,,3\n"} {
		if _, err := ReadReport(strings.NewReader(bad)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: muốn ErrInvalid, nhận được %v", bad, err)
		}
	}
}

// Đơn đã đảo thì coi như sổ không có.
func TestTask17_ReversedPayment(t *testing.T) {
	l := newLedger(t)
	payAt(t, l, "123", noon)
	payAt(t, l, "huy", noon)
	id := must[string](t)(activePayment(t, l, "huy"))
	must[Transaction](t)(l.Reverse(t.Context(), id, "undo", "tin giả"))
	wantDiff(t, l, day("nowpayments", nil, row("payment", "123", 100)), 1)
	wantDiff(t, l, day("nowpayments", nil, row("payment", "123", 100), row("payment", "huy", 100)), 1, "LỆCH payment huy")
}

func activePayment(t *testing.T, l *Ledger, paymentID string) (id string, err error) {
	err = l.inTx(t.Context(), func(tx pgx.Tx) error {
		id, err = activeTx(t.Context(), tx, "payment_received", paymentID)
		return err
	})
	return id, err
}
