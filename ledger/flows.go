package ledger

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Các luồng tiền mà service khác sẽ gọi. Mỗi hàm ghép luật ở rules.go với post hoặc hold.
// Bên gọi chỉ báo việc đã xảy ra, không tự chọn debit hay credit.
//
// Khi mở tiền hoặc hoàn tiền, bên gọi chỉ đưa mã đơn. Số tiền, phí và shop đọc lại từ sổ,
// nên bên gọi có gửi nhầm cũng không làm sai sổ.

type Payment struct {
	ID, ShopID, Provider, Currency string
	Amount, Fee                    Amount // Fee là phí của mình
	OccurredAt                     time.Time
}

// Settlement là một đợt nhà cung cấp chuyển tiền về, có thể gồm đơn của nhiều shop.
type Settlement struct {
	ID, Provider, Currency string
	Gross, ProviderFee     Amount
	OccurredAt             time.Time
}

// RefundSource là nơi tiền hoàn rời đi.
type RefundSource string

const (
	RefundFromProvider RefundSource = "provider" // tiền còn ở nhà cung cấp, họ hoàn cho khách
	RefundFromWallet   RefundSource = "wallet"   // tiền đã về ví, mình gửi lại cho khách
)

type Payout struct {
	ID, ShopID, Currency string
	Amount               Amount
}

// OpenBook mở đủ 6 tài khoản cho một shop, cái nào có rồi thì lấy lại.
func (l *Ledger) OpenBook(ctx context.Context, shopID, provider, currency string) (Book, error) {
	b, err := l.openPlatform(ctx, provider, currency)
	if err != nil {
		return Book{}, err
	}
	if b.ShopPending, err = l.open(ctx, "Shop "+shopID+": chưa rút được", ShopPending, OwnerShop, shopID, "", currency); err != nil {
		return Book{}, err
	}
	b.ShopAvailable, err = l.openShopAvailable(ctx, shopID, currency)
	return b, err
}

// openPlatform mở 4 tài khoản của mình.
func (l *Ledger) openPlatform(ctx context.Context, provider, currency string) (b Book, err error) {
	if b.HeldByProvider, err = l.open(ctx, provider+" đang giữ", HeldByProvider, OwnerPlatform, PlatformID, provider, currency); err != nil {
		return Book{}, err
	}
	if b.OurWallet, err = l.openWallet(ctx, currency); err != nil {
		return Book{}, err
	}
	if b.ProviderFeePaid, err = l.open(ctx, "Phí trả nhà cung cấp", ProviderFeePaid, OwnerPlatform, PlatformID, "", currency); err != nil {
		return Book{}, err
	}
	b.OurFeeEarned, err = l.open(ctx, "Phí mình thu", OurFeeEarned, OwnerPlatform, PlatformID, "", currency)
	return b, err
}

func (l *Ledger) openWallet(ctx context.Context, currency string) (string, error) {
	return l.open(ctx, "Ví của mình", OurWallet, OwnerPlatform, PlatformID, "", currency)
}

func (l *Ledger) openShopAvailable(ctx context.Context, shopID, currency string) (string, error) {
	return l.open(ctx, "Shop "+shopID+": rút được", ShopAvailable, OwnerShop, shopID, "", currency)
}

func (l *Ledger) open(ctx context.Context, name string, t AccountType, ownerType, ownerID, provider, currency string) (string, error) {
	if currency == "" {
		return "", fmt.Errorf("%w: thiếu loại tiền", ErrInvalid)
	}
	acc, err := l.OpenAccount(ctx, NewAccount{name, t, ownerType, ownerID, provider, currency})
	if err != nil {
		return "", fmt.Errorf("mở %s: %w", name, err)
	}
	return acc.ID, nil
}

func needID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: thiếu mã", ErrInvalid)
	}
	return nil
}

func paymentKey(id string) string { return "payment:" + id + ":finished" }
func refundKey(id string) string  { return "refund:" + id + ":hold" }
func payoutKey(id string) string  { return "payout:" + id + ":hold" }

// releaseKey là key mở tiền, đi theo key của đơn. Đơn được sửa thì có key mở tiền mới.
func releaseKey(paymentKey string) string {
	return strings.TrimSuffix(paymentKey, ":finished") + ":release"
}

// PaymentReceived ghi việc khách đã trả tiền.
func (l *Ledger) PaymentReceived(ctx context.Context, p Payment) (Transaction, error) {
	if err := needID(p.ID); err != nil {
		return Transaction{}, err
	}
	b, err := l.OpenBook(ctx, p.ShopID, p.Provider, p.Currency)
	if err != nil {
		return Transaction{}, err
	}
	entries, err := paymentReceived(b, p.Amount, p.Fee)
	if err != nil {
		return Transaction{}, err
	}
	return l.Post(ctx, NewTransaction{
		Type: "payment_received", ReferenceType: "payment", ReferenceID: p.ID,
		Description: "Khách trả " + p.Amount.String(), IdempotencyKey: paymentKey(p.ID),
		OccurredAt: p.OccurredAt, Entries: entries, Slot: slotFor(p.ID),
	})
}

// ProviderSettled ghi việc tiền đã về ví.
func (l *Ledger) ProviderSettled(ctx context.Context, s Settlement) (Transaction, error) {
	if err := needID(s.ID); err != nil {
		return Transaction{}, err
	}
	b, err := l.openPlatform(ctx, s.Provider, s.Currency)
	if err != nil {
		return Transaction{}, err
	}
	entries, err := providerSettled(b, s.Gross, s.ProviderFee)
	if err != nil {
		return Transaction{}, err
	}
	return l.Post(ctx, NewTransaction{
		Type: "provider_settled", ReferenceType: "settlement", ReferenceID: s.ID,
		Description: "Tiền về ví " + s.Gross.Sub(s.ProviderFee).String(), IdempotencyKey: "settlement:" + s.ID,
		OccurredAt: s.OccurredAt, Entries: entries, Slot: slotFor(s.ID),
	})
}

// recordedPayment là một đơn đọc lại từ sổ.
type recordedPayment struct {
	book             Book // chỉ có HeldByProvider, ShopPending, OurFeeEarned
	transactionID    string
	key              string // idempotency key của bản đang dùng, đổi mỗi lần sửa đơn
	shopID, provider string
	currency         string
	amount, net      Amount // net = amount - fee
	slot             int    // ngăn đã dùng ở tài khoản nóng
}

// readPayment đọc đơn từ sổ, lấy bản mới nhất nếu đơn đã được sửa.
// Đơn chưa ghi hoặc đã bị đảo thì ErrPaymentNotFound.
func readPayment(ctx context.Context, tx pgx.Tx, paymentID string) (recordedPayment, error) {
	id, err := activeTx(ctx, tx, "payment_received", paymentID)
	if errors.Is(err, ErrTransactionNotFound) {
		return recordedPayment{}, fmt.Errorf("%w: %s", ErrPaymentNotFound, paymentID)
	}
	if err != nil {
		return recordedPayment{}, err
	}
	rows, err := tx.Query(ctx, `
		SELECT t.idempotency_key, a.account_type, a.id::text, a.owner_id, coalesce(a.provider_code, ''), a.currency, e.amount, e.slot
		FROM ledger_transactions t
		JOIN ledger_entries e ON e.transaction_id = t.id
		JOIN accounts a ON a.id = e.account_id
		WHERE t.id = $1::uuid`, id)
	if err != nil {
		return recordedPayment{}, err
	}
	defer rows.Close()
	p := recordedPayment{transactionID: id}
	for rows.Next() {
		var typ, id, owner, provider string
		var amount Amount
		var slot int
		if err := rows.Scan(&p.key, &typ, &id, &owner, &provider, &p.currency, &amount, &slot); err != nil {
			return recordedPayment{}, err
		}
		switch AccountType(typ) {
		case HeldByProvider:
			p.book.HeldByProvider, p.provider, p.amount, p.slot = id, provider, amount, slot
		case ShopPending:
			p.book.ShopPending, p.shopID, p.net = id, owner, amount
		case OurFeeEarned:
			p.book.OurFeeEarned = id
		}
	}
	return p, rows.Err()
}

// lockPayment khóa đơn, để mở tiền, hoàn tiền và sửa của cùng một đơn không chạy chồng lên nhau.
// Luôn khóa dòng gốc, kể cả khi đơn đã được sửa, nên mọi bên đều khóa cùng một chỗ.
//
// Nếu không khóa: hoàn tiền thấy đơn chưa mở nên giữ tiền ở shop_pending, cùng lúc đó tiền của đơn
// được mở sang shop_available. Khoản giữ khi đó sẽ ăn vào tiền của đơn khác.
func lockPayment(ctx context.Context, tx pgx.Tx, paymentID string) (recordedPayment, error) {
	_, err := tx.Exec(ctx, `SELECT 1 FROM ledger_transactions WHERE idempotency_key = $1 FOR UPDATE`, paymentKey(paymentID))
	if err != nil {
		return recordedPayment{}, err
	}
	return readPayment(ctx, tx, paymentID)
}

// activeTx tìm giao dịch của đơn đang có hiệu lực, tức là chưa bị đảo.
// Không có thì ErrTransactionNotFound.
func activeTx(ctx context.Context, tx pgx.Tx, transactionType, paymentID string) (id string, err error) {
	err = tx.QueryRow(ctx, `
		SELECT id::text FROM ledger_transactions t
		WHERE t.reference_type = 'payment' AND t.reference_id = $1 AND t.transaction_type = $2
		AND NOT EXISTS (SELECT 1 FROM ledger_transactions r WHERE r.reverses_transaction_id = t.id)`,
		paymentID, transactionType).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrTransactionNotFound
	}
	return id, err
}

// isReleased cho biết tiền của đơn đã mở cho shop rút chưa.
func isReleased(ctx context.Context, tx pgx.Tx, paymentID string) (bool, error) {
	_, err := activeTx(ctx, tx, "shop_funds_released", paymentID)
	if errors.Is(err, ErrTransactionNotFound) {
		return false, nil
	}
	return err == nil, err
}

// notRefunded trả ErrAlreadyRefunded nếu đơn đang hoàn hoặc đã hoàn.
func notRefunded(ctx context.Context, tx pgx.Tx, paymentID string) error {
	var refunding bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM holds WHERE payment_id = $1 AND reason = 'refund' AND status <> 'released')`,
		paymentID).Scan(&refunding)
	if err == nil && refunding {
		return fmt.Errorf("%w: %s", ErrAlreadyRefunded, paymentID)
	}
	return err
}

// ReleaseShopFunds mở phần tiền của một đơn cho shop rút. Chỉ gọi khi tiền của đơn đã về ví.
// Đơn đang hoàn hoặc đã hoàn thì ErrAlreadyRefunded.
func (l *Ledger) ReleaseShopFunds(ctx context.Context, paymentID string, at time.Time) (Transaction, error) {
	var shopID, currency string
	err := l.inTx(ctx, func(tx pgx.Tx) error {
		p, err := readPayment(ctx, tx, paymentID)
		shopID, currency = p.shopID, p.currency
		return err
	})
	if err != nil {
		return Transaction{}, err
	}
	available, err := l.openShopAvailable(ctx, shopID, currency)
	if err != nil {
		return Transaction{}, err
	}

	var out Transaction
	err = l.inTx(ctx, func(tx pgx.Tx) error {
		p, err := lockPayment(ctx, tx, paymentID)
		if err != nil {
			return err
		}
		released, err := isReleased(ctx, tx, paymentID)
		if err != nil {
			return err
		}
		if !released {
			if err := notRefunded(ctx, tx, paymentID); err != nil {
				return err
			}
		}
		p.book.ShopAvailable = available
		entries, err := shopFundsReleased(p.book, p.net)
		if err != nil {
			return err
		}
		out, err = post(ctx, tx, NewTransaction{ // đã mở rồi thì post trả lại kết quả cũ
			Type: "shop_funds_released", ReferenceType: "payment", ReferenceID: paymentID,
			Description: "Cho shop rút " + p.net.String(), IdempotencyKey: releaseKey(p.key),
			OccurredAt: at, Entries: entries,
		}, postOptions{})
		return err
	})
	if err != nil {
		return Transaction{}, err
	}
	return out, nil
}

// StartRefund giữ phần tiền của shop trước khi gọi nhà cung cấp hoàn tiền. Hoàn đủ cả đơn.
//
// Tiền đã mở cho shop thì giữ ở shop_available, chưa mở thì giữ ở shop_pending.
// Mỗi đơn chỉ hoàn được một lần, dù dùng mã hoàn khác. Lần trước thất bại thì được thử lại bằng mã mới.
func (l *Ledger) StartRefund(ctx context.Context, refundID, paymentID string) (Hold, error) {
	if err := needID(refundID); err != nil {
		return Hold{}, err
	}
	var h Hold
	err := l.inTx(ctx, func(tx pgx.Tx) error {
		p, err := lockPayment(ctx, tx, paymentID)
		if err != nil {
			return err
		}
		old, err := findHold(ctx, tx, refundKey(refundID))
		if err == nil { // mã hoàn này đã gửi rồi
			if old.PaymentID != paymentID {
				return fmt.Errorf("%w: %s", ErrIdempotencyConflict, refundID)
			}
			h = old
			h.CustomerAmount = p.amount
			return nil
		}
		if !errors.Is(err, ErrHoldNotFound) {
			return err
		}
		from := p.book.ShopPending
		released, err := isReleased(ctx, tx, paymentID)
		if err != nil {
			return err
		}
		if released {
			err := tx.QueryRow(ctx, `
				SELECT id::text FROM accounts WHERE account_type = 'shop_available' AND owner_id = $1 AND currency = $2`,
				p.shopID, p.currency).Scan(&from)
			if err != nil {
				return err
			}
		}
		h, err = placeHold(ctx, tx, NewHold{
			AccountID: from, Amount: p.net, Reason: "refund", ReferenceID: refundID,
			PaymentID: paymentID, IdempotencyKey: refundKey(refundID),
		})
		h.CustomerAmount = p.amount
		return err
	})
	if err != nil {
		return Hold{}, err
	}
	return h, nil
}

// RefundSucceeded chốt khoản giữ và ghi sổ, khi chắc chắn khách đã nhận tiền.
// Tiền lấy từ đúng tài khoản đang giữ (hold.AccountID).
//
// paidFrom là nơi tiền rời đi. Ghi nhầm nơi thì tổng vẫn cân nhưng số dư ví trong sổ sẽ khác ví thật.
func (l *Ledger) RefundSucceeded(ctx context.Context, refundID string, paidFrom RefundSource, at time.Time) (Transaction, error) {
	if paidFrom != RefundFromProvider && paidFrom != RefundFromWallet {
		return Transaction{}, fmt.Errorf("%w: paid_from phải là provider hoặc wallet, không phải %q", ErrInvalid, paidFrom)
	}
	h, err := findHold(ctx, l.pool, refundKey(refundID))
	if err != nil {
		return Transaction{}, err
	}
	var p recordedPayment
	err = l.inTx(ctx, func(tx pgx.Tx) error {
		p, err = readPayment(ctx, tx, h.PaymentID)
		return err
	})
	if err != nil {
		return Transaction{}, err
	}
	paidBy := p.book.HeldByProvider
	if paidFrom == RefundFromWallet {
		if paidBy, err = l.openWallet(ctx, p.currency); err != nil {
			return Transaction{}, err
		}
	}
	entries, err := refundCompleted(p.book, h.AccountID, paidBy, p.amount, p.amount.Sub(p.net))
	if err != nil {
		return Transaction{}, err
	}
	return l.CompleteHold(ctx, h.ID, NewTransaction{
		Type: "refund_completed", ReferenceType: "refund", ReferenceID: refundID,
		Description: "Hoàn " + p.amount.String() + " cho khách", IdempotencyKey: "refund:" + refundID + ":succeeded",
		OccurredAt: at, Entries: entries, Slot: p.slot, // cùng ngăn với đơn gốc
	})
}

// RefundFailed nhả tiền khi chắc chắn không hoàn được. Timeout không phải là thất bại.
func (l *Ledger) RefundFailed(ctx context.Context, refundID string) error {
	h, err := findHold(ctx, l.pool, refundKey(refundID))
	if err != nil {
		return err
	}
	return l.ReleaseHold(ctx, h.ID)
}

// StartPayout giữ tiền trước khi gửi cho shop. Chỉ lấy từ shop_available.
func (l *Ledger) StartPayout(ctx context.Context, p Payout) (Hold, error) {
	if err := needID(p.ID); err != nil {
		return Hold{}, err
	}
	available, err := l.openShopAvailable(ctx, p.ShopID, p.Currency)
	if err != nil {
		return Hold{}, err
	}
	return l.PlaceHold(ctx, NewHold{
		AccountID: available, Amount: p.Amount, Reason: "payout",
		ReferenceID: p.ID, IdempotencyKey: payoutKey(p.ID),
	})
}

// PayoutSucceeded ghi sổ khi tiền đã tới shop và đủ xác nhận.
func (l *Ledger) PayoutSucceeded(ctx context.Context, payoutID string, at time.Time) (Transaction, error) {
	h, err := findHold(ctx, l.pool, payoutKey(payoutID))
	if err != nil {
		return Transaction{}, err
	}
	var currency string
	if err := l.pool.QueryRow(ctx, `SELECT currency FROM accounts WHERE id = $1::uuid`, h.AccountID).Scan(&currency); err != nil {
		return Transaction{}, err
	}
	wallet, err := l.openWallet(ctx, currency)
	if err != nil {
		return Transaction{}, err
	}
	entries, err := shopPaidOut(Book{ShopAvailable: h.AccountID, OurWallet: wallet}, h.Amount)
	if err != nil {
		return Transaction{}, err
	}
	return l.CompleteHold(ctx, h.ID, NewTransaction{
		Type: "shop_paid_out", ReferenceType: "payout", ReferenceID: payoutID,
		Description: "Trả shop " + h.Amount.String(), IdempotencyKey: "payout:" + payoutID + ":succeeded",
		OccurredAt: at, Entries: entries,
	})
}

// PayoutFailed nhả tiền khi chắc chắn chưa gửi được.
func (l *Ledger) PayoutFailed(ctx context.Context, payoutID string) error {
	h, err := findHold(ctx, l.pool, payoutKey(payoutID))
	if err != nil {
		return err
	}
	return l.ReleaseHold(ctx, h.ID)
}

// ShopBalance là tiền của một shop, theo một loại tiền.
type ShopBalance struct {
	Pending   Amount // chưa rút được
	Available Amount // rút được ngay, đã trừ phần đang giữ
	Held      Amount // đang giữ để hoàn hoặc trả shop, tính cả hai tài khoản
}

// GetShopBalance đọc số dư của shop. Shop chưa có tài khoản nào thì ErrAccountNotFound.
func (l *Ledger) GetShopBalance(ctx context.Context, shopID, currency string) (ShopBalance, error) {
	var out ShopBalance
	var n int
	err := l.pool.QueryRow(ctx, `
		SELECT count(*),
		       coalesce(sum(b.available_amount) FILTER (WHERE a.account_type = 'shop_pending'), 0),
		       coalesce(sum(b.available_amount) FILTER (WHERE a.account_type = 'shop_available'), 0),
		       coalesce(sum(b.held_amount), 0)
		FROM accounts a JOIN account_balances b ON b.account_id = a.id
		WHERE a.owner_type = 'shop' AND a.owner_id = $1 AND a.currency = $2`, shopID, currency,
	).Scan(&n, &out.Pending, &out.Available, &out.Held)
	if err != nil {
		return ShopBalance{}, err
	}
	if n == 0 {
		return ShopBalance{}, fmt.Errorf("%w: shop %s, %s", ErrAccountNotFound, shopID, currency)
	}
	return out, nil
}
