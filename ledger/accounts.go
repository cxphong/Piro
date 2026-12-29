package ledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// OpenAccount mở tài khoản kèm số dư 0 ở mọi ngăn.
//
// Quy tắc:
//   - Ghi accounts và account_balances trong cùng một transaction.
//   - increases_on lấy từ in.Type.IncreasesOn(), can_be_negative từ in.Type.CanBeNegative().
//   - ProviderCode rỗng thì lưu NULL.
//   - Mở trùng (cùng loại, chủ, nhà cung cấp, loại tiền) thì trả tài khoản cũ, kể cả khi
//     nhiều request mở cùng lúc.
//   - Schema từ chối vì khai sai loại (mã 23514) thì trả ErrInvalid.
//
// INSERT không trả về dòng nào (pgx.ErrNoRows) nghĩa là đã tồn tại, lúc đó SELECT lại.
// provider_code có thể NULL nên phải so bằng IS NOT DISTINCT FROM.
func (l *Ledger) OpenAccount(ctx context.Context, in NewAccount) (Account, error) {
	acc := Account{NewAccount: in}
	var provider *string
	if in.ProviderCode != "" {
		provider = &in.ProviderCode
	}
	err := l.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO accounts (id, name, account_type, owner_type, owner_id, provider_code, increases_on, currency)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT DO NOTHING
			RETURNING id::text`,
			in.Name, string(in.Type), in.OwnerType, in.OwnerID, provider, string(in.Type.IncreasesOn()), in.Currency,
		).Scan(&acc.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.QueryRow(ctx, `
				SELECT id::text, name FROM accounts
				WHERE account_type = $1 AND owner_type = $2 AND owner_id = $3
				  AND provider_code IS NOT DISTINCT FROM $4 AND currency = $5`,
				string(in.Type), in.OwnerType, in.OwnerID, provider, in.Currency,
			).Scan(&acc.ID, &acc.Name)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO account_balances (account_id, slot, can_be_negative)
			SELECT $1::uuid, generate_series(0, $3::int - 1), $2`,
			acc.ID, in.Type.CanBeNegative(), in.Type.Slots())
		return err
	})
	if pgCode(err) == "23514" {
		return Account{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err != nil {
		return Account{}, err
	}
	return acc, nil
}

// GetBalance đọc số dư hiện tại, cộng tất cả các ngăn.
//
// Không có tài khoản thì trả ErrAccountNotFound.
func (l *Ledger) GetBalance(ctx context.Context, accountID string) (Balance, error) {
	var b Balance
	var n int
	err := l.pool.QueryRow(ctx, `
		SELECT count(*), coalesce(sum(total_amount), 0), coalesce(sum(held_amount), 0), coalesce(sum(available_amount), 0)
		FROM account_balances WHERE account_id = $1::uuid`, accountID,
	).Scan(&n, &b.Total, &b.Held, &b.Available)
	if err != nil {
		return Balance{}, err
	}
	if n == 0 {
		return Balance{}, ErrAccountNotFound
	}
	return b, nil
}
