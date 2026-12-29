// Lệnh ledger chạy HTTP API.
//
//	ledger migrate   tạo bảng trong database trống
//	ledger correct   nhân viên sửa đơn ghi nhầm số tiền
//	ledger check     tìm sổ lệch và tiền kẹt, có thì in ra và thoát với mã 1
//	ledger reconcile so sổ với báo cáo của nhà cung cấp hoặc của ví, có lệch thì thoát với mã 1
//	ledger           chạy server, tự kiểm tra định kỳ
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"omnipay/ledger"
	"omnipay/ledger/httpapi"
	"omnipay/ledger/watch"
)

func main() {
	if err := run(); err != nil {
		slog.Error("ledger dừng", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dbURL := os.Getenv("LEDGER_DATABASE_URL")
	if dbURL == "" {
		return errors.New("thiếu LEDGER_DATABASE_URL")
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("nối database: %w", err)
	}

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "migrate":
			if err := ledger.CreateSchema(ctx, pool); err != nil {
				return err
			}
			slog.Info("đã có đủ bảng")
			return nil
		case "correct":
			return correct(ctx, ledger.New(pool), os.Args[2:])
		case "check":
			return check(ctx, ledger.New(pool))
		case "reconcile":
			return reconcile(ctx, ledger.New(pool), os.Args[2:])
		default:
			return fmt.Errorf("không có lệnh %q", os.Args[1])
		}
	}

	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil))) // JSON để công cụ gom log đọc được
	token := os.Getenv("LEDGER_API_TOKEN")
	if len(token) < 32 {
		return errors.New("LEDGER_API_TOKEN phải có ít nhất 32 ký tự")
	}
	addr := os.Getenv("LEDGER_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8090"
	}
	limits, err := readLimits()
	if err != nil {
		return err
	}
	every, err := readDuration("LEDGER_CHECK_EVERY", 10*time.Minute)
	if err != nil {
		return err
	}
	l := ledger.New(pool)
	w := &watch.Watcher{Check: func(ctx context.Context) ([]ledger.Problem, error) { return l.FindProblems(ctx, limits) }}
	if address := os.Getenv("LEDGER_ALERT_WEBHOOK"); address != "" {
		w.Send = watch.Webhook(address)
	} else {
		slog.Warn("chưa có LEDGER_ALERT_WEBHOOK, cảnh báo chỉ nằm trong log")
	}
	go w.Run(ctx, every)

	srv := &http.Server{
		Addr:              addr,
		Handler:           httpapi.New(l, token),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       time.Minute,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("ledger đang chạy", "addr", addr)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done(): // Ctrl+C hoặc lệnh dừng: làm xong request đang dở rồi mới tắt
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

// correct sửa một đơn ghi nhầm. Đây là lệnh riêng, không nằm trong HTTP API,
// để service api không tự sửa sổ được.
func correct(ctx context.Context, l *ledger.Ledger, args []string) error {
	var c ledger.Correction
	flags := flag.NewFlagSet("correct", flag.ContinueOnError)
	flags.StringVar(&c.ID, "id", "", "mã lần sửa, chạy lại cùng mã thì không sửa thêm")
	flags.StringVar(&c.PaymentID, "payment", "", "mã đơn")
	amount := flags.String("amount", "", "số tiền đúng, theo đơn vị nhỏ nhất")
	fee := flags.String("fee", "", "phí đúng")
	flags.StringVar(&c.Reason, "reason", "", "vì sao sửa, ai duyệt")
	if err := flags.Parse(args); err != nil {
		return err
	}
	var err error
	if c.Amount, err = ledger.ParseAmount(*amount); err != nil {
		return fmt.Errorf("-amount: %w", err)
	}
	if c.Fee, err = ledger.ParseAmount(*fee); err != nil {
		return fmt.Errorf("-fee: %w", err)
	}
	t, err := l.CorrectPayment(ctx, c)
	if err != nil {
		return err
	}
	slog.Info("đã sửa đơn", "payment", c.PaymentID, "transaction", t.ID, "đã sửa từ trước", t.Replayed)
	return nil
}

func check(ctx context.Context, l *ledger.Ledger) error {
	limits, err := readLimits()
	if err != nil {
		return err
	}
	problems, err := l.FindProblems(ctx, limits)
	if err != nil {
		return err
	}
	for _, p := range problems {
		fmt.Println(p.Detail)
	}
	if len(problems) > 0 {
		return fmt.Errorf("có %d chuyện cần xem", len(problems))
	}
	fmt.Println("ổn: sổ đúng, không có tiền kẹt")
	return nil
}

func readLimits() (limits ledger.Limits, err error) {
	if limits.Hold, err = readDuration("LEDGER_HOLD_LIMIT", time.Hour); err != nil {
		return limits, err
	}
	limits.Payment, err = readDuration("LEDGER_PAYMENT_LIMIT", 72*time.Hour)
	return limits, err
}

// readDuration đọc biến môi trường như "10m" hoặc "72h".
func readDuration(name string, fallback time.Duration) (time.Duration, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s phải là khoảng thời gian như 10m hoặc 72h, đang là %q", name, raw)
	}
	return d, nil
}

// reconcile so sổ với một báo cáo CSV. Chỉ đọc, không sửa sổ.
func reconcile(ctx context.Context, l *ledger.Ledger, args []string) error {
	var in ledger.ReconcileInput
	flags := flag.NewFlagSet("reconcile", flag.ContinueOnError)
	flags.StringVar(&in.Source, "source", "", "mã nhà cung cấp, hoặc wallet")
	flags.StringVar(&in.Currency, "currency", "", "loại tiền")
	from := flags.String("from", "", "đầu kỳ, như 2026-12-24T00:00:00+07:00")
	to := flags.String("to", "", "cuối kỳ, không tính đúng lúc này")
	file := flags.String("file", "", "báo cáo CSV có ba cột kind,id,amount")
	balance := flags.String("balance", "", "số dư thật lúc này ở nguồn đó, bỏ trống thì không so")
	if err := flags.Parse(args); err != nil {
		return err
	}
	var err error
	if in.From, err = time.Parse(time.RFC3339, *from); err != nil {
		return fmt.Errorf("-from: %w", err)
	}
	if in.To, err = time.Parse(time.RFC3339, *to); err != nil {
		return fmt.Errorf("-to: %w", err)
	}
	if *balance != "" {
		b, err := ledger.ParseAmount(*balance)
		if err != nil {
			return fmt.Errorf("-balance: %w", err)
		}
		in.Balance = &b
	}
	f, err := os.Open(*file)
	if err != nil {
		return err
	}
	defer f.Close()
	if in.Rows, err = ledger.ReadReport(f); err != nil {
		return err
	}
	res, err := l.Reconcile(ctx, in)
	if err != nil {
		return err
	}
	wrong := 0
	for _, d := range res.Differences {
		label := "LỆCH"
		if d.Waiting {
			label = "CHỜ"
		} else {
			wrong++
		}
		fmt.Printf("%-4s  %s %s: %s\n", label, d.Kind, d.ID, d.Detail)
	}
	fmt.Printf("báo cáo %d dòng, khớp %d, lệch %d, chờ %d\n", len(in.Rows), res.Matched, wrong, len(res.Differences)-wrong)
	if in.Balance == nil {
		fmt.Println("chưa so số dư, thêm -balance để so")
	}
	if wrong > 0 {
		return fmt.Errorf("có %d chỗ lệch", wrong)
	}
	return nil
}
