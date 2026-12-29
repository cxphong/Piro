package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Problem là một chỗ cần người xem.
type Problem struct {
	Key    string // cùng một chỗ thì luôn cùng Key, để không báo đi báo lại
	Detail string
}

// Limits là chờ bao lâu thì coi là kẹt.
type Limits struct {
	Hold    time.Duration // tiền đang giữ mà chưa biết kết quả
	Payment time.Duration // khách đã trả mà chưa mở cho shop rút
}

// maxStuck chặn số dòng đọc mỗi loại. Kẹt nhiều hơn thế thì báo dần theo cái cũ nhất.
const maxStuck = 1000

// FindProblems tìm sổ lệch và tiền kẹt quá lâu. Rỗng nghĩa là ổn. Chỉ đọc, không sửa gì.
//
// Tiền kẹt không phải là sổ sai: sổ vẫn cân, nhưng có việc bên ngoài chưa ai làm nốt,
// ví dụ gửi tiền bị timeout rồi không ai đi hỏi lại kết quả.
func (l *Ledger) FindProblems(ctx context.Context, limit Limits) ([]Problem, error) {
	wrong, err := l.CheckBooks(ctx)
	if err != nil {
		return nil, fmt.Errorf("kiểm tra sổ: %w", err)
	}
	var out []Problem
	if len(wrong) > 0 {
		// Số lưu và số tính lại đổi theo từng đơn, nên Key chỉ có số chỗ lệch. Lệch thêm chỗ thì báo lại.
		out = append(out, Problem{
			Key:    fmt.Sprintf("books:%d", len(wrong)),
			Detail: fmt.Sprintf("SỔ LỆCH ở %d chỗ, đầu tiên: %s", len(wrong), wrong[0]),
		})
	}

	holds, err := l.stuck(ctx, `
		SELECT 'hold:' || id, reason || ' ' || reference_id || ': đang giữ tiền mà chưa có kết quả', created_at
		FROM holds WHERE status = 'holding' AND created_at < $1
		ORDER BY created_at LIMIT $2`, limit.Hold)
	if err != nil {
		return nil, fmt.Errorf("tìm khoản giữ bị kẹt: %w", err)
	}
	payments, err := l.stuck(ctx, `
		SELECT 'payment:' || t.reference_id, 'đơn ' || t.reference_id || ': khách đã trả mà chưa mở cho shop rút', t.created_at
		FROM ledger_transactions t
		WHERE t.transaction_type = 'payment_received' AND t.reference_type = 'payment' AND t.created_at < $1
		  AND NOT EXISTS (SELECT 1 FROM ledger_transactions r WHERE r.reverses_transaction_id = t.id)
		  AND NOT EXISTS (SELECT 1 FROM holds h
		                  WHERE h.payment_id = t.reference_id AND h.reason = 'refund' AND h.status <> 'released')
		  AND NOT EXISTS (SELECT 1 FROM ledger_transactions s
		                  WHERE s.reference_type = 'payment' AND s.reference_id = t.reference_id
		                    AND s.transaction_type = 'shop_funds_released'
		                    AND NOT EXISTS (SELECT 1 FROM ledger_transactions r WHERE r.reverses_transaction_id = s.id))
		ORDER BY t.created_at LIMIT $2`, limit.Payment)
	if err != nil {
		return nil, fmt.Errorf("tìm đơn bị kẹt: %w", err)
	}
	return append(append(out, holds...), payments...), nil
}

func (l *Ledger) stuck(ctx context.Context, sql string, limit time.Duration) ([]Problem, error) {
	now := time.Now()
	rows, err := l.pool.Query(ctx, sql, now.Add(-limit), maxStuck)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Problem, error) {
		var p Problem
		var since time.Time
		err := r.Scan(&p.Key, &p.Detail, &since)
		p.Detail += fmt.Sprintf(", đã %s", now.Sub(since).Round(time.Minute))
		return p, err
	})
}
