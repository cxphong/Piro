package ledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Thứ tự khóa luôn là: đơn (nếu có), dòng holds, rồi tới account_balances. Giữ đúng thứ tự này ở cả
// ba hàm bên dưới để không deadlock.

// PlaceHold giữ tiền lại trước khi gọi ra ngoài. Tổng số dư không đổi, chỉ phần khả dụng giảm.
//
// Quy tắc:
//   - Số tiền phải lớn hơn 0 và phải có key, nếu không thì ErrInvalid.
//   - Khả dụng không đủ thì ErrInsufficientFunds và không để lại dòng holds nào.
//   - Cùng key, cùng tài khoản, cùng số tiền thì trả lại khoản giữ cũ. Khác thì ErrIdempotencyConflict.
//
// 100 request cùng lúc vẫn không giữ quá số dư. Vì lockBalances khóa số dư trước khi đọc.
func (l *Ledger) PlaceHold(ctx context.Context, in NewHold) (Hold, error) {
	var h Hold
	err := l.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		h, err = placeHold(ctx, tx, in)
		return err
	})
	if err != nil {
		return Hold{}, err
	}
	return h, nil
}

// placeHold làm phần giữ tiền bên trong transaction đã mở sẵn.
func placeHold(ctx context.Context, tx pgx.Tx, in NewHold) (Hold, error) {
	if in.Amount.Sign() <= 0 || in.IdempotencyKey == "" {
		return Hold{}, fmt.Errorf("%w: khoản giữ cần số tiền lớn hơn 0 và key", ErrInvalid)
	}
	var paymentID *string
	if in.PaymentID != "" {
		paymentID = &in.PaymentID
	}
	h := Hold{AccountID: in.AccountID, PaymentID: in.PaymentID, Amount: in.Amount, Status: HoldHolding}
	err := tx.QueryRow(ctx, `
		INSERT INTO holds (id, account_id, amount, reason, reference_id, payment_id, status, idempotency_key)
		VALUES (gen_random_uuid(), $1::uuid, $2, $3, $4, $5, 'holding', $6)
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING id::text`,
		in.AccountID, in.Amount, in.Reason, in.ReferenceID, paymentID, in.IdempotencyKey).Scan(&h.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		old, err := findHold(ctx, tx, in.IdempotencyKey)
		if err != nil {
			return Hold{}, err
		}
		if old.AccountID != in.AccountID || old.PaymentID != in.PaymentID || old.Amount.Cmp(in.Amount) != 0 {
			return Hold{}, fmt.Errorf("%w: %s", ErrIdempotencyConflict, in.IdempotencyKey)
		}
		return old, nil
	}
	if pgConstraint(err) == "one_refund_per_payment" {
		return Hold{}, fmt.Errorf("%w: %s", ErrAlreadyRefunded, in.PaymentID)
	}
	if pgCode(err) == "23503" {
		return Hold{}, ErrAccountNotFound
	}
	if err != nil {
		return Hold{}, err
	}
	accounts, err := lockBalances(ctx, tx, []string{in.AccountID}, 0)
	if err != nil {
		return Hold{}, err
	}
	a := accounts[in.AccountID]
	a.Held = a.Held.Add(in.Amount)
	if a.Total.Cmp(a.Held) < 0 {
		return Hold{}, ErrInsufficientFunds
	}
	return h, saveBalance(ctx, tx, in.AccountID, a)
}

// querier là phần chung của pool và transaction, để findHold dùng được ở cả hai nơi.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// findHold tìm khoản giữ theo key, không khóa.
func findHold(ctx context.Context, q querier, key string) (Hold, error) {
	var h Hold
	err := q.QueryRow(ctx, `SELECT id::text, account_id::text, coalesce(payment_id, ''), amount, status FROM holds WHERE idempotency_key = $1`, key).
		Scan(&h.ID, &h.AccountID, &h.PaymentID, &h.Amount, &h.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Hold{}, fmt.Errorf("%w: %s", ErrHoldNotFound, key)
	}
	return h, err
}

// lockHold đọc khoản giữ theo id và khóa nó lại.
func lockHold(ctx context.Context, tx pgx.Tx, id string) (Hold, error) {
	var h Hold
	err := tx.QueryRow(ctx, `
		SELECT id::text, account_id::text, coalesce(payment_id, ''), amount, status FROM holds WHERE id = $1::uuid FOR UPDATE`, id).
		Scan(&h.ID, &h.AccountID, &h.PaymentID, &h.Amount, &h.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Hold{}, fmt.Errorf("%w: %s", ErrHoldNotFound, id)
	}
	return h, err
}

// ReleaseHold nhả tiền khi chắc chắn việc bên ngoài thất bại. Không ghi sổ.
//
// Nhả lần hai thì không làm gì và không báo lỗi. Đã chốt rồi mà nhả thì ErrHoldClosed.
func (l *Ledger) ReleaseHold(ctx context.Context, holdID string) error {
	return l.inTx(ctx, func(tx pgx.Tx) error {
		h, err := lockHold(ctx, tx, holdID)
		if err != nil {
			return err
		}
		switch h.Status {
		case HoldReleased:
			return nil
		case HoldCompleted:
			return ErrHoldClosed
		}
		accounts, err := lockBalances(ctx, tx, []string{h.AccountID}, 0)
		if err != nil {
			return err
		}
		a := accounts[h.AccountID]
		a.Held = a.Held.Sub(h.Amount)
		if err := saveBalance(ctx, tx, h.AccountID, a); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE holds SET status = 'released', closed_at = now() WHERE id = $1::uuid`, h.ID)
		return err
	})
}

// CompleteHold chốt khoản giữ thành giao dịch, khi việc bên ngoài đã thành công.
//
// Quy tắc:
//   - Nhả held_amount, ghi sổ và đổi trạng thái hold trong cùng một transaction.
//   - in phải lấy đúng số tiền đã giữ ra khỏi đúng tài khoản đã giữ, nếu không thì ErrInvalid.
//     Hàm takes ở dưới kiểm tra.
//   - Chốt hai lần với cùng key thì chỉ ghi sổ một lần, lần sau trả Replayed.
//   - Đã nhả rồi mà chốt, hoặc đã chốt mà chốt lại bằng key khác, thì ErrHoldClosed.
//
// Cẩn thận: nếu key giao dịch đã được ghi từ trước mà hold vẫn đang holding thì có gì đó sai,
// trả ErrIdempotencyConflict chứ đừng chốt.
func (l *Ledger) CompleteHold(ctx context.Context, holdID string, in NewTransaction) (Transaction, error) {
	var out Transaction
	err := l.inTx(ctx, func(tx pgx.Tx) error {
		h, err := lockHold(ctx, tx, holdID)
		if err != nil {
			return err
		}
		switch h.Status {
		case HoldReleased:
			return ErrHoldClosed
		case HoldCompleted:
			var key string
			err := tx.QueryRow(ctx, `
				SELECT t.idempotency_key FROM holds h JOIN ledger_transactions t ON t.id = h.transaction_id
				WHERE h.id = $1::uuid`, h.ID).Scan(&key)
			if err != nil {
				return err
			}
			if key != in.IdempotencyKey {
				return ErrHoldClosed
			}
			out, err = post(ctx, tx, in, postOptions{}) // key đã có, nên chỉ so nội dung
			return err
		}
		if !takes(in.Entries, h) {
			return fmt.Errorf("%w: giao dịch không khớp khoản giữ %s", ErrInvalid, h.ID)
		}
		out, err = post(ctx, tx, in, postOptions{unhold: &h})
		if err != nil {
			return err
		}
		if out.Replayed {
			return fmt.Errorf("%w: %s đã ghi mà khoản giữ chưa chốt", ErrIdempotencyConflict, in.IdempotencyKey)
		}
		_, err = tx.Exec(ctx, `
			UPDATE holds SET status = 'completed', transaction_id = $2::uuid, closed_at = now()
			WHERE id = $1::uuid`, h.ID, out.ID)
		return err
	})
	if err != nil {
		return Transaction{}, err
	}
	return out, nil
}

// takes kiểm tra các dòng có lấy đúng h.Amount ra khỏi tài khoản đã giữ không.
// Chỉ giữ tiền ở tài khoản của shop, loại này ghi debit là giảm.
func takes(entries []Entry, h Hold) bool {
	var out Amount
	for _, e := range entries {
		if e.AccountID != h.AccountID {
			continue
		}
		if e.Direction == Debit {
			out = out.Add(e.Amount)
		} else {
			out = out.Sub(e.Amount)
		}
	}
	return out.Cmp(h.Amount) == 0
}
