package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// CheckBooks là job kiểm tra sổ hằng ngày. Trả về danh sách chỗ lệch, rỗng nghĩa là sổ đúng.
//
// Với từng ngăn của từng tài khoản, kiểm tra:
//   - total_amount bằng tổng các dòng (cùng bên với increases_on là cộng, khác bên là trừ).
//   - held_amount bằng tổng các khoản giữ đang ở trạng thái holding. Khoản giữ luôn ở ngăn 0.
//
// Phải kiểm tra từng ngăn, vì hai ngăn lệch ngược nhau thì cộng lại vẫn khớp.
//
// Mỗi chỗ lệch là một câu có tên tài khoản, số đang lưu và số tính lại.
// Dùng hai câu con thay vì JOIN cả ledger_entries lẫn holds, vì JOIN làm số dòng bị nhân lên.
func (l *Ledger) CheckBooks(ctx context.Context) ([]string, error) {
	rows, err := l.pool.Query(ctx, `
		WITH entries AS (
			SELECT e.account_id, e.slot,
			       sum(CASE WHEN e.direction = a.increases_on THEN e.amount ELSE -e.amount END) AS total
			FROM ledger_entries e JOIN accounts a ON a.id = e.account_id
			GROUP BY e.account_id, e.slot
		), holding AS (
			SELECT account_id, 0 AS slot, sum(amount) AS held FROM holds WHERE status = 'holding' GROUP BY account_id
		), x AS (
			SELECT a.name, slot, coalesce(b.total_amount, 0) AS total_amount, coalesce(e.total, 0) AS real_total,
			       coalesce(b.held_amount, 0) AS held_amount, coalesce(h.held, 0) AS real_held
			FROM account_balances b
			FULL JOIN entries e USING (account_id, slot)
			FULL JOIN holding h USING (account_id, slot)
			JOIN accounts a ON a.id = account_id
		)
		SELECT name, slot, total_amount, real_total, held_amount, real_held FROM x
		WHERE total_amount <> real_total OR held_amount <> real_held
		ORDER BY name, slot`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
		var name string
		var slot int
		var total, realTotal, held, realHeld Amount
		err := r.Scan(&name, &slot, &total, &realTotal, &held, &realHeld)
		return fmt.Sprintf("%s, ngăn %d: tổng lưu %s, tính lại %s; đang giữ lưu %s, tính lại %s",
			name, slot, total, realTotal, held, realHeld), err
	})
}

// BalanceAt tính tổng số dư tại một thời điểm trong quá khứ, từ các dòng trong sổ.
//
// Tính theo occurred_at (lúc việc xảy ra), gồm cả đúng thời điểm at.
// Không có tài khoản thì ErrAccountNotFound.
func (l *Ledger) BalanceAt(ctx context.Context, accountID string, at time.Time) (Amount, error) {
	var total Amount
	err := l.pool.QueryRow(ctx, `
		SELECT coalesce((
			SELECT sum(CASE WHEN e.direction = a.increases_on THEN e.amount ELSE -e.amount END)
			FROM ledger_entries e JOIN ledger_transactions t ON t.id = e.transaction_id
			WHERE e.account_id = a.id AND t.occurred_at <= $2), 0)
		FROM accounts a WHERE a.id = $1::uuid`, accountID, at).Scan(&total)
	if errors.Is(err, pgx.ErrNoRows) {
		return Amount{}, ErrAccountNotFound
	}
	return total, err
}
