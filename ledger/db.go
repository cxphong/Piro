package ledger

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/001_schema.sql
var schemaSQL string

type Ledger struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Ledger { return &Ledger{pool: pool} }

// CreateSchema tạo 5 bảng. Đã có bảng accounts thì không làm gì.
func CreateSchema(ctx context.Context, pool *pgxpool.Pool) error {
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('accounts') IS NOT NULL`).Scan(&exists); err != nil || exists {
		return err
	}
	_, err := pool.Exec(ctx, schemaSQL)
	return err
}

// Ping kiểm tra còn nối được database không.
func (l *Ledger) Ping(ctx context.Context) error { return l.pool.Ping(ctx) }

// pgCode trả về mã lỗi của Postgres, ví dụ 23505 là trùng unique. Không phải lỗi Postgres thì trả "".
func pgCode(err error) string {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// pgConstraint trả về tên ràng buộc bị vi phạm, ví dụ not_enough_money.
func pgConstraint(err error) string {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		return e.ConstraintName
	}
	return ""
}

// inTx chạy fn trong một transaction. fn trả lỗi thì hủy hết, không lỗi thì commit.
//
// Khi hai transaction chờ nhau, Postgres hủy một bên để bên kia chạy tiếp. Bên bị hủy phải làm lại:
//   - Lỗi 40P01 (deadlock) hoặc 40001 (serialization) thì chạy lại cả transaction từ đầu.
//   - Tối đa 5 lần, giữa các lần nghỉ một chút, có ngẫu nhiên để hai bên không đụng lại nhau.
//   - Lỗi khác thì trả về ngay. ctx bị hủy thì dừng.
func (l *Ledger) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	const maxAttempts = 5
	for attempt := 1; ; attempt++ {
		err := pgx.BeginFunc(ctx, l.pool, fn)
		code := pgCode(err)
		if strings.HasPrefix(code, "22") { // dữ liệu Postgres không nhận, như số quá dài
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if code != "40P01" && code != "40001" {
			return err
		}
		if attempt == maxAttempts {
			return fmt.Errorf("vẫn deadlock sau %d lần: %w", maxAttempts, err)
		}
		wait := time.Duration(attempt)*5*time.Millisecond + rand.N(10*time.Millisecond)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
