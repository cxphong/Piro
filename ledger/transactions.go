package ledger

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Post ghi một giao dịch gồm nhiều dòng cộng trừ. Đây là hàm quan trọng nhất của ledger.
func (l *Ledger) Post(ctx context.Context, in NewTransaction) (Transaction, error) {
	var out Transaction
	err := l.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = post(ctx, tx, in, postOptions{})
		return err
	})
	if err != nil {
		return Transaction{}, err
	}
	return out, nil
}

// postOptions là phần thêm cho đảo giao dịch và chốt khoản giữ.
type postOptions struct {
	reversesID string // giao dịch gốc bị đảo, "" nếu không phải bút toán đảo
	unhold     *Hold  // khoản giữ cần nhả ngay trong giao dịch này, nil nếu không có
}

// post làm phần ghi sổ bên trong transaction đã mở sẵn.
//
// Các bước, tất cả trong một transaction:
//  1. validate(in).
//  2. INSERT ledger_transactions, lấy id.
//  3. lockBalances các tài khoản liên quan.
//  4. Kiểm tra debit bằng credit theo từng loại tiền. Lệch thì ErrUnbalanced.
//  5. Với từng dòng: tính số dư mới (cùng bên với IncreasesOn thì cộng, khác thì trừ),
//     INSERT ledger_entries kèm balance_after. Một tài khoản có thể xuất hiện nhiều lần.
//  6. Số dư khả dụng cuối cùng bị âm thì ErrInsufficientFunds, trừ tài khoản được phép âm.
//  7. UPDATE account_balances.
//
// Chống ghi trùng ở bước 2: key đã có thì INSERT không trả về dòng nào, lúc đó đọc giao dịch cũ.
// Hash giống thì trả id cũ và Replayed, không ghi gì thêm. Hash khác thì ErrIdempotencyConflict.
func post(ctx context.Context, tx pgx.Tx, in NewTransaction, opt postOptions) (Transaction, error) {
	// 1. Kiểm tra dữ liệu.
	if err := validate(in); err != nil {
		return Transaction{}, err
	}
	hash := requestHash(in, opt.reversesID)
	var reverses *string
	if opt.reversesID != "" {
		reverses = &opt.reversesID
	}

	// 2. Ghi đầu giao dịch, key trùng thì trả lại kết quả cũ.
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO ledger_transactions (id, transaction_type, reference_type, reference_id, description,
		                                 idempotency_key, request_hash, reverses_transaction_id, occurred_at)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7::uuid, $8)
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING id::text`,
		in.Type, in.ReferenceType, in.ReferenceID, in.Description, in.IdempotencyKey, hash, reverses, in.OccurredAt,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		var oldHash []byte
		err := tx.QueryRow(ctx, `SELECT id::text, request_hash FROM ledger_transactions WHERE idempotency_key = $1`,
			in.IdempotencyKey).Scan(&id, &oldHash)
		if err != nil {
			return Transaction{}, err
		}
		if !bytes.Equal(hash, oldHash) {
			return Transaction{}, fmt.Errorf("%w: %s", ErrIdempotencyConflict, in.IdempotencyKey)
		}
		return Transaction{ID: id, Replayed: true}, nil
	}
	if err != nil {
		return Transaction{}, err
	}

	// 3. Khóa số dư các tài khoản liên quan.
	ids := make([]string, 0, len(in.Entries))
	for _, e := range in.Entries {
		ids = append(ids, e.AccountID)
	}
	accounts, err := lockBalances(ctx, tx, ids, in.Slot)
	if err != nil {
		return Transaction{}, err
	}

	// 4. Debit phải bằng credit.
	diff := map[string]Amount{} // loại tiền -> debit trừ credit
	for _, e := range in.Entries {
		cur := accounts[e.AccountID].Currency
		if e.Direction == Debit {
			diff[cur] = diff[cur].Add(e.Amount)
		} else {
			diff[cur] = diff[cur].Sub(e.Amount)
		}
	}
	for cur, d := range diff {
		if d.Sign() != 0 {
			return Transaction{}, fmt.Errorf("%w: %s lệch %s", ErrUnbalanced, cur, d)
		}
	}

	// 5. Tính số dư mới và ghi từng dòng.
	if opt.unhold != nil {
		a := accounts[opt.unhold.AccountID]
		a.Held = a.Held.Sub(opt.unhold.Amount)
	}
	for _, e := range in.Entries {
		a := accounts[e.AccountID]
		if e.Direction == a.IncreasesOn {
			a.Total = a.Total.Add(e.Amount)
		} else {
			a.Total = a.Total.Sub(e.Amount)
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (transaction_id, account_id, direction, amount, currency, slot, balance_after)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7)`,
			id, e.AccountID, string(e.Direction), e.Amount, a.Currency, a.Slot, a.Total)
		if err != nil {
			return Transaction{}, err
		}
	}
	// 6 và 7. Không cho âm, rồi lưu số dư.
	for accountID, a := range accounts {
		if !a.CanBeNegative && a.Total.Cmp(a.Held) < 0 {
			return Transaction{}, fmt.Errorf("%w: tài khoản %s", ErrInsufficientFunds, accountID)
		}
		if err := saveBalance(ctx, tx, accountID, a); err != nil {
			return Transaction{}, err
		}
	}
	return Transaction{ID: id}, nil
}

// validate kiểm tra những gì không cần đọc database.
func validate(in NewTransaction) error {
	switch {
	case in.IdempotencyKey == "":
		return fmt.Errorf("%w: thiếu idempotency key", ErrInvalid)
	case in.OccurredAt.IsZero():
		return fmt.Errorf("%w: thiếu thời điểm xảy ra", ErrInvalid)
	case len(in.Entries) < 2:
		return fmt.Errorf("%w: cần ít nhất 2 dòng", ErrInvalid)
	}
	for _, e := range in.Entries {
		if e.Amount.Sign() <= 0 {
			return fmt.Errorf("%w: số tiền phải lớn hơn 0", ErrInvalid)
		}
		if e.Direction != Debit && e.Direction != Credit {
			return fmt.Errorf("%w: direction %q", ErrInvalid, e.Direction)
		}
	}
	return nil
}

// requestHash là dấu vân tay của nội dung giao dịch. Mô tả, thời điểm và ngăn không tính vào,
// vì gửi lại cùng một việc mà khác câu chữ thì vẫn là việc đó.
func requestHash(in NewTransaction, reversesID string) []byte {
	type line struct{ Account, Direction, Amount string }
	lines := make([]line, 0, len(in.Entries))
	for _, e := range in.Entries {
		lines = append(lines, line{e.AccountID, string(e.Direction), e.Amount.String()})
	}
	raw, err := json.Marshal([]any{in.Type, in.ReferenceType, in.ReferenceID, reversesID, lines})
	if err != nil {
		panic(err) // chỉ có chuỗi nên không xảy ra
	}
	sum := sha256.Sum256(raw)
	return sum[:]
}

// lockedAccount là số dư đã khóa, không ai khác sửa được cho tới khi transaction kết thúc.
type lockedAccount struct {
	Slot          int
	Total, Held   Amount
	CanBeNegative bool
	IncreasesOn   Direction
	Currency      string
}

// lockBalances khóa và đọc các dòng số dư.
//
// Đọc đủ các tài khoản, thiếu cái nào thì ErrAccountNotFound. ids có thể bị trùng.
// Khóa bằng FOR UPDATE và luôn theo thứ tự account_id. Nếu A sang B khóa A trước,
// còn B sang A khóa B trước, hai bên sẽ chờ nhau mãi (deadlock).
//
// Tài khoản nóng thì chỉ khóa một ngăn, nên các đơn ở ngăn khác vẫn chạy được.
//
// FOR UPDATE OF b chỉ khóa bảng số dư, không khóa accounts.
func lockBalances(ctx context.Context, tx pgx.Tx, ids []string, slot int) (map[string]*lockedAccount, error) {
	want := slices.Clone(ids)
	slices.Sort(want)
	want = slices.Compact(want)

	rows, err := tx.Query(ctx, `
		SELECT b.account_id::text, b.slot, b.total_amount, b.held_amount, b.can_be_negative, a.increases_on, a.currency
		FROM account_balances b JOIN accounts a ON a.id = b.account_id
		WHERE b.account_id = ANY($1::text[]::uuid[])
		  AND b.slot = CASE WHEN a.account_type = ANY($2::text[]) THEN $3::int ELSE 0 END
		ORDER BY b.account_id
		FOR UPDATE OF b`, want, hotTypes, slot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]*lockedAccount, len(want))
	for rows.Next() {
		var id, inc string
		a := &lockedAccount{}
		if err := rows.Scan(&id, &a.Slot, &a.Total, &a.Held, &a.CanBeNegative, &inc, &a.Currency); err != nil {
			return nil, err
		}
		a.IncreasesOn = Direction(inc)
		out[id] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range want {
		if out[id] == nil {
			return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, id)
		}
	}
	return out, nil
}

// hotTypes là các loại tài khoản chia nhiều ngăn.
var hotTypes = []string{string(HeldByProvider), string(OurFeeEarned)}

// slotFor chọn ngăn cho một mã đơn. Cùng mã thì luôn ra cùng ngăn.
func slotFor(id string) int {
	h := fnv.New32a()
	h.Write([]byte(id))
	return int(h.Sum32() % hotSlots)
}

// saveBalance ghi lại số dư của tài khoản đã khóa.
func saveBalance(ctx context.Context, tx pgx.Tx, accountID string, a *lockedAccount) error {
	_, err := tx.Exec(ctx, `
		UPDATE account_balances SET total_amount = $2, held_amount = $3, updated_at = now()
		WHERE account_id = $1::uuid AND slot = $4`, accountID, a.Total, a.Held, a.Slot)
	if pgConstraint(err) == "not_enough_money" {
		return fmt.Errorf("%w: tài khoản %s", ErrInsufficientFunds, accountID)
	}
	return err
}

// Reverse ghi một giao dịch mới ngược bên với giao dịch gốc. Giao dịch gốc giữ nguyên.
//
// Quy tắc:
//   - Đọc các dòng của giao dịch gốc theo thứ tự id, đổi bên từng dòng, rồi ghi bằng post.
//   - Dùng lại ngăn của giao dịch gốc, để ngăn đó trở về như cũ.
//   - Type "reversal", ReferenceType "transaction", ReferenceID là id giao dịch gốc.
//   - Không có giao dịch gốc thì ErrTransactionNotFound.
//   - Đảo lần hai bằng key khác thì ErrAlreadyReversed. Cùng key thì trả lại kết quả cũ.
//
// Cột reverses_transaction_id là unique, đụng thì Postgres báo mã 23505.
func (l *Ledger) Reverse(ctx context.Context, transactionID, idempotencyKey, reason string) (Transaction, error) {
	var out Transaction
	err := l.inTx(ctx, func(tx pgx.Tx) (err error) {
		out, err = reverse(ctx, tx, transactionID, idempotencyKey, reason)
		return err
	})
	if err != nil {
		return Transaction{}, reversedTwice(err)
	}
	return out, nil
}

// reverse làm phần đảo bên trong transaction đã mở sẵn.
func reverse(ctx context.Context, tx pgx.Tx, transactionID, idempotencyKey, reason string) (Transaction, error) {
	rows, err := tx.Query(ctx, `
		SELECT account_id::text, direction, amount, slot FROM ledger_entries
		WHERE transaction_id = $1::uuid ORDER BY id`, transactionID)
	if err != nil {
		return Transaction{}, err
	}
	var slot int
	entries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Entry, error) {
		var e Entry
		var dir string
		var s int
		err := r.Scan(&e.AccountID, &dir, &e.Amount, &s)
		slot = max(slot, s) // tài khoản thường luôn là ngăn 0
		e.Direction = Direction(dir).Opposite()
		return e, err
	})
	if err != nil {
		return Transaction{}, err
	}
	if len(entries) == 0 {
		return Transaction{}, ErrTransactionNotFound
	}
	return post(ctx, tx, NewTransaction{
		Type: "reversal", ReferenceType: "transaction", ReferenceID: transactionID,
		Description: reason, IdempotencyKey: idempotencyKey, OccurredAt: time.Now(), Entries: entries, Slot: slot,
	}, postOptions{reversesID: transactionID})
}

// reversedTwice đổi lỗi trùng của Postgres thành ErrAlreadyReversed, lỗi khác thì giữ nguyên.
func reversedTwice(err error) error {
	if pgCode(err) == "23505" && pgConstraint(err) == "ledger_transactions_reverses_transaction_id_key" {
		return ErrAlreadyReversed
	}
	return err
}
