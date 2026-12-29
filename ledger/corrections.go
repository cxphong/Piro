package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Correction là yêu cầu của nhân viên sửa một đơn đã ghi sai số tiền hoặc phí.
type Correction struct {
	ID        string // mã lần sửa, gửi lại cùng mã thì không sửa thêm
	PaymentID string
	Amount    Amount // số đúng
	Fee       Amount // phí đúng
	Reason    string // vì sao sửa, ai duyệt
}

// CorrectPayment sửa đơn ghi nhầm số tiền. Dòng cũ giữ nguyên, chỉ ghi thêm.
//
// Ví dụ đơn 100 ghi nhầm thành 1000. Trong cùng một transaction:
//  1. Ghi đơn đúng 100.
//  2. Đơn đã mở cho shop rút thì mở phần đúng, rồi đảo phần mở sai.
//  3. Đảo đơn sai 1000.
//
// Ghi số đúng trước rồi mới đảo số sai, để số dư giữa chừng không âm khi kết quả cuối vẫn đủ tiền.
//
// Quy tắc:
//   - Đơn đang hoặc đã hoàn thì ErrAlreadyRefunded, vì tiền đã trả khách theo số cũ.
//   - Shop đã rút mất phần ghi dư thì ErrInsufficientFunds và không ghi gì. Phải đòi shop trước.
//   - Số mới giống số cũ thì ErrInvalid.
//   - Chỉ sửa số tiền và phí. Ghi nhầm shop thì chưa sửa được bằng hàm này.
//   - Không đảo đơn bằng Reverse trước khi gọi hàm này, hàm tự đảo.
func (l *Ledger) CorrectPayment(ctx context.Context, c Correction) (Transaction, error) {
	if c.ID == "" || c.PaymentID == "" || c.Reason == "" {
		return Transaction{}, fmt.Errorf("%w: sửa đơn cần mã sửa, mã đơn và lý do", ErrInvalid)
	}
	var old recordedPayment
	err := l.inTx(ctx, func(tx pgx.Tx) (err error) {
		old, err = readPayment(ctx, tx, c.PaymentID)
		return err
	})
	if err != nil {
		return Transaction{}, err
	}
	// Đơn cũ phí 0 thì không có dòng phí, nên mở đủ tài khoản thay vì đọc từ đơn.
	book, err := l.OpenBook(ctx, old.shopID, old.provider, old.currency)
	if err != nil {
		return Transaction{}, err
	}
	entries, err := paymentReceived(book, c.Amount, c.Fee)
	if err != nil {
		return Transaction{}, err
	}
	key := correctedKey(c.PaymentID, c.ID)

	var out Transaction
	err = l.inTx(ctx, func(tx pgx.Tx) error {
		p, err := lockPayment(ctx, tx, c.PaymentID)
		if err != nil {
			return err
		}
		right := NewTransaction{
			Type: "payment_received", ReferenceType: "payment", ReferenceID: c.PaymentID,
			Description: "Sửa đơn thành " + c.Amount.String() + ": " + c.Reason, IdempotencyKey: key,
			OccurredAt: time.Now(), Entries: entries, Slot: p.slot,
		}
		done, err := keyUsed(ctx, tx, key)
		if err != nil {
			return err
		}
		if done { // gửi lại: post so nội dung rồi trả kết quả cũ
			out, err = post(ctx, tx, right, postOptions{})
			return err
		}
		if err := notRefunded(ctx, tx, c.PaymentID); err != nil {
			return err
		}
		net := c.Amount.Sub(c.Fee)
		if c.Amount.Cmp(p.amount) == 0 && net.Cmp(p.net) == 0 {
			return fmt.Errorf("%w: đơn %s đã đúng số này", ErrInvalid, c.PaymentID)
		}
		release, err := activeTx(ctx, tx, "shop_funds_released", c.PaymentID)
		if err != nil && !errors.Is(err, ErrTransactionNotFound) {
			return err
		}

		// Khóa hết số dư một lần. Khóa dần ở từng bước thì không còn đúng thứ tự và dễ deadlock.
		all := []string{book.HeldByProvider, book.OurFeeEarned, book.ShopPending, book.ShopAvailable}
		if _, err := lockBalances(ctx, tx, all, p.slot); err != nil {
			return err
		}

		if out, err = post(ctx, tx, right, postOptions{}); err != nil {
			return err
		}
		if release != "" {
			again, err := shopFundsReleased(book, net)
			if err != nil {
				return err
			}
			_, err = post(ctx, tx, NewTransaction{
				Type: "shop_funds_released", ReferenceType: "payment", ReferenceID: c.PaymentID,
				Description: "Cho shop rút " + net.String(), IdempotencyKey: releaseKey(key),
				OccurredAt: time.Now(), Entries: again,
			}, postOptions{})
			if err != nil {
				return err
			}
			if _, err := reverse(ctx, tx, release, "correction:"+key+":undo_release", c.Reason); err != nil {
				return err
			}
		}
		_, err = reverse(ctx, tx, p.transactionID, "correction:"+key+":undo_payment", c.Reason)
		return err
	})
	if err != nil {
		return Transaction{}, reversedTwice(err)
	}
	return out, nil
}

// correctedKey là key của đơn sau khi sửa. Đơn gốc dùng paymentKey.
func correctedKey(paymentID, correctionID string) string {
	return "payment:" + paymentID + ":corrected:" + correctionID
}

func keyUsed(ctx context.Context, tx pgx.Tx, key string) (used bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ledger_transactions WHERE idempotency_key = $1)`, key).Scan(&used)
	return used, err
}
