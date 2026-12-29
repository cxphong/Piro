package ledger

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// SourceWallet là đối soát với ví thật. Nguồn khác là tên nhà cung cấp.
const SourceWallet = "wallet"

// ReconcileInput là một lần so sổ với một nguồn bên ngoài.
type ReconcileInput struct {
	Source   string // SourceWallet hoặc mã nhà cung cấp
	Currency string
	From, To time.Time // báo cáo gồm các việc từ From tới trước To
	Rows     []ReportRow
	Balance  *Amount // số dư thật lúc này ở nguồn đó, nil thì không so
}

// Difference là một chỗ sổ và bên ngoài không khớp.
type Difference struct {
	Kind, ID string
	Detail   string
	Waiting  bool // có thể chỉ là lệch thời gian, lần đối soát sau xem lại
}

type ReconcileResult struct {
	Matched     int
	Differences []Difference
}

// edge: việc xảy ra sát đầu hoặc cuối kỳ có thể nằm ở báo cáo kỳ bên cạnh.
const edge = time.Hour

// Mỗi nguồn nhìn vào một tài khoản, và chỉ thấy vài loại việc.
//
//	nhà cung cấp: khách trả 100, tiền về 100 (chưa trừ phí), hoàn 100
//	ví:           tiền về 99 (đã trừ phí), trả shop 98, hoàn 100 nếu mình tự gửi
//
// Phí nhà cung cấp không so riêng: họ trừ nhiều hơn mình nghĩ thì tiền về ví sẽ lệch.
var kindsSeen = map[bool][]string{ // key: có phải ví không
	false: {"payment", "settlement", "refund"},
	true:  {"settlement", "payout", "refund"},
}

// Reconcile so sổ với báo cáo bên ngoài. Chỉ đọc và chỉ ra chỗ lệch, không bao giờ tự sửa sổ:
// lệch là dấu hiệu có lỗi, sửa cho khớp là giấu lỗi đi.
//
//   - Dòng trong báo cáo thì tìm trong toàn bộ sổ, không giới hạn thời gian.
//   - Dòng trong sổ thuộc kỳ này mà báo cáo không có thì là lệch.
//   - Báo cáo có hai dòng cùng mã thì là lệch, vì có thể khách trả hai lần.
func (l *Ledger) Reconcile(ctx context.Context, in ReconcileInput) (ReconcileResult, error) {
	wallet := in.Source == SourceWallet
	switch {
	case in.Source == "" || in.Currency == "":
		return ReconcileResult{}, fmt.Errorf("%w: thiếu nguồn hoặc loại tiền", ErrInvalid)
	case !in.From.Before(in.To):
		return ReconcileResult{}, fmt.Errorf("%w: thời điểm đầu phải trước thời điểm cuối", ErrInvalid)
	case len(in.Rows) == 0:
		// Báo cáo trống thường là tải hỏng. Chạy tiếp thì mọi đơn đều bị báo là không có thật.
		return ReconcileResult{}, fmt.Errorf("%w: báo cáo không có dòng nào", ErrInvalid)
	}
	ids := make([]string, 0, len(in.Rows))
	for _, r := range in.Rows {
		if !slices.Contains(kindsSeen[wallet], r.Kind) {
			return ReconcileResult{}, fmt.Errorf("%w: báo cáo của %s không thể có %q", ErrInvalid, in.Source, r.Kind)
		}
		ids = append(ids, r.ID)
	}

	// Đọc tất cả từ cùng một thời điểm, để đơn vừa ghi giữa chừng không tạo ra lệch giả.
	var out ReconcileResult
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, l.pool, opts, func(tx pgx.Tx) error {
		account, err := sourceAccount(ctx, tx, in.Source, in.Currency)
		if err != nil {
			return err
		}
		booked, err := bookedItems(ctx, tx, account, in.From, in.To, ids)
		if err != nil {
			return err
		}
		holds, err := holdStatuses(ctx, tx, ids)
		if err != nil {
			return err
		}
		out = compare(in, booked, holds)
		if in.Balance == nil {
			return nil
		}
		d, err := compareBalance(ctx, tx, in, account)
		if d != nil {
			out.Differences = append(out.Differences, *d)
		}
		return err
	})
	if err != nil {
		return ReconcileResult{}, err
	}
	return out, nil
}

type itemKey struct{ kind, id string }

// bookedItem là một việc đã ghi trong sổ, nhìn từ tài khoản của nguồn.
type bookedItem struct {
	itemKey
	amount Amount
	at     time.Time
}

// compare là phần so, không đụng database.
func compare(in ReconcileInput, booked []bookedItem, holds map[itemKey]string) ReconcileResult {
	var out ReconcileResult
	add := func(k itemKey, waiting bool, format string, args ...any) {
		out.Differences = append(out.Differences, Difference{k.kind, k.id, fmt.Sprintf(format, args...), waiting})
	}
	book := map[itemKey]bookedItem{}
	for _, b := range booked {
		book[b.itemKey] = b
	}
	seen := map[itemKey]bool{}
	for _, r := range in.Rows {
		k := itemKey{r.Kind, r.ID}
		if seen[k] {
			add(k, false, "báo cáo có hai dòng cùng mã, dòng sau %s. Xem khách có trả hai lần không", r.Amount)
			continue
		}
		seen[k] = true
		b, ok := book[k]
		switch {
		case ok && b.amount.Cmp(r.Amount) == 0:
			out.Matched++
		case ok:
			add(k, false, "sổ ghi %s, bên ngoài %s", b.amount, r.Amount)
		case holds[k] == HoldHolding:
			add(k, false, "bên ngoài đã xong %s, sổ vẫn đang giữ tiền. Báo succeeded cho ledger", r.Amount)
		case holds[k] == HoldReleased:
			add(k, false, "bên ngoài đã xong %s, nhưng sổ đã nhả tiền lại cho shop. Khóa rút của shop này rồi xử lý ngay", r.Amount)
		default:
			add(k, false, "bên ngoài có %s, sổ không có. Xác minh rồi ghi bổ sung", r.Amount)
		}
	}
	for _, b := range booked {
		if seen[b.itemKey] || b.at.Before(in.From) || !b.at.Before(in.To) {
			continue
		}
		if b.at.Before(in.From.Add(edge)) || !b.at.Before(in.To.Add(-edge)) {
			add(b.itemKey, true, "sổ ghi %s, báo cáo chưa có. Sát giờ cắt kỳ nên có thể nằm ở báo cáo kỳ bên cạnh", b.amount)
		} else {
			add(b.itemKey, false, "sổ ghi %s, bên ngoài không có. Có thể là tin giả hoặc ghi nhầm", b.amount)
		}
	}
	return out
}

func sourceAccount(ctx context.Context, tx pgx.Tx, source, currency string) (id string, err error) {
	accountType, provider := HeldByProvider, &source
	if source == SourceWallet {
		accountType, provider = OurWallet, nil
	}
	err = tx.QueryRow(ctx, `
		SELECT id::text FROM accounts
		WHERE account_type = $1 AND provider_code IS NOT DISTINCT FROM $2 AND currency = $3`,
		string(accountType), provider, currency).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: %s, %s", ErrAccountNotFound, source, currency)
	}
	return id, err
}

// bookedItems đọc các việc còn hiệu lực của tài khoản: xảy ra trong kỳ, hoặc có mã nằm trong báo cáo.
//
// Đơn đã sửa thì lấy số mới nhưng tính theo lúc khách trả, tức là lần ghi đầu tiên.
func bookedItems(ctx context.Context, tx pgx.Tx, account string, from, to time.Time, ids []string) ([]bookedItem, error) {
	rows, err := tx.Query(ctx, `
		WITH items AS (
			SELECT t.reference_type AS kind, t.reference_id AS id, e.amount,
			       (SELECT min(f.occurred_at) FROM ledger_transactions f
			        WHERE f.reference_type = t.reference_type AND f.reference_id = t.reference_id
			          AND f.transaction_type = t.transaction_type) AS at
			FROM ledger_entries e JOIN ledger_transactions t ON t.id = e.transaction_id
			WHERE e.account_id = $1::uuid AND t.transaction_type <> 'reversal'
			  AND NOT EXISTS (SELECT 1 FROM ledger_transactions r WHERE r.reverses_transaction_id = t.id)
		)
		SELECT kind, id, amount, at FROM items
		WHERE (at >= $2 AND at < $3) OR id = ANY($4)
		ORDER BY at, id`, account, from, to, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (b bookedItem, err error) {
		err = r.Scan(&b.kind, &b.id, &b.amount, &b.at)
		return b, err
	})
}

// holdStatuses đọc trạng thái khoản giữ của các mã trong báo cáo.
func holdStatuses(ctx context.Context, tx pgx.Tx, ids []string) (map[itemKey]string, error) {
	rows, err := tx.Query(ctx, `SELECT reason, reference_id, status FROM holds WHERE reference_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[itemKey]string{}
	for rows.Next() {
		var k itemKey
		var status string
		if err := rows.Scan(&k.kind, &k.id, &status); err != nil {
			return nil, err
		}
		out[k] = status
	}
	return out, rows.Err()
}

// compareBalance so số dư thật với sổ. Đây là lưới cuối: việc nào sót ở cả báo cáo lẫn sổ thì số dư vẫn lộ ra.
//
// Tiền đang giữ để trả shop hoặc hoàn khách có thể đã rời ví mà chưa ghi sổ, nên ví thật ít hơn trong mức đó là chờ,
// chưa phải lệch. Hoàn khách thì tính đủ số khách đã trả, vì khoản giữ chỉ là phần của shop.
func compareBalance(ctx context.Context, tx pgx.Tx, in ReconcileInput, account string) (*Difference, error) {
	var book, sending Amount
	err := tx.QueryRow(ctx, `
		SELECT (SELECT sum(total_amount) FROM account_balances WHERE account_id = $1::uuid),
		       (SELECT coalesce(sum(CASE h.reason WHEN 'payout' THEN h.amount ELSE paid.amount END), 0)
		        FROM holds h JOIN accounts a ON a.id = h.account_id
		        LEFT JOIN LATERAL (
		          SELECT e.amount FROM ledger_transactions t
		          JOIN ledger_entries e ON e.transaction_id = t.id JOIN accounts p ON p.id = e.account_id
		          WHERE t.reference_type = 'payment' AND t.reference_id = h.payment_id AND t.transaction_type = 'payment_received'
		            AND p.account_type = 'held_by_provider'
		            AND NOT EXISTS (SELECT 1 FROM ledger_transactions r WHERE r.reverses_transaction_id = t.id)
		        ) paid ON true
		        WHERE h.status = 'holding' AND a.currency = $2)`,
		account, in.Currency).Scan(&book, &sending)
	if err != nil {
		return nil, err
	}
	missing := book.Sub(*in.Balance)
	if missing.Sign() == 0 {
		return nil, nil
	}
	d := &Difference{Kind: "balance", ID: in.Source, Detail: fmt.Sprintf("sổ có %s, thật có %s", book, *in.Balance)}
	if in.Source == SourceWallet && missing.Sign() > 0 && missing.Cmp(sending) <= 0 {
		d.Waiting = true
		d.Detail += fmt.Sprintf(". Đang giữ %s để trả shop hoặc hoàn khách, có thể đã gửi mà chưa ghi sổ", sending)
	}
	return d, nil
}
