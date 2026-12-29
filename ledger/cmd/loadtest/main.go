// Lệnh loadtest đo ledger ghi được bao nhiêu đơn mỗi giây.
//
// Nó tạo một schema riêng trong database, bắn PaymentReceived liên tục từ nhiều worker,
// kiểm tra lại sổ rồi xóa schema. Chỉ chạy với database để test.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"omnipay/ledger"
)

func main() {
	workers := flag.Int("workers", 32, "số request cùng lúc")
	shops := flag.Int("shops", 200, "số shop, đơn chia đều ngẫu nhiên")
	duration := flag.Duration("time", 10*time.Second, "đo trong bao lâu")
	delay := flag.Duration("delay", 0, "thêm độ trễ mạng cho mỗi lần hỏi database, ví dụ 1ms")
	flag.Parse()
	if err := run(*workers, *shops, *duration, *delay); err != nil {
		log.Fatal(err)
	}
}

func run(workers, shops int, duration, delay time.Duration) (err error) {
	ctx := context.Background()
	url := os.Getenv("LEDGER_TEST_DB")
	if url == "" {
		url = "postgres://ledger:ledger@localhost:55432/ledger?sslmode=disable"
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return err
	}
	schema := fmt.Sprintf("loadtest_%d", time.Now().UnixNano())
	cfg.MaxConns = int32(workers)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	if delay > 0 {
		dial := cfg.ConnConfig.DialFunc
		cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			return slowConn{c, delay}, err
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		return err
	}
	defer func() {
		if _, dropErr := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err == nil {
			err = dropErr
		}
	}()
	if err := ledger.CreateSchema(ctx, pool); err != nil {
		return err
	}
	l := ledger.New(pool)
	for i := range shops {
		if _, err := l.OpenBook(ctx, shopID(i), "nowpayments", "USDT"); err != nil {
			return err
		}
	}

	latencies := make([][]time.Duration, workers)
	errs := make([]error, workers)
	start := time.Now()
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for n := 0; time.Since(start) < duration; n++ {
				t := time.Now()
				_, err := l.PaymentReceived(ctx, ledger.Payment{
					ID: fmt.Sprintf("%d-%d", w, n), ShopID: shopID(rand.N(shops)), Provider: "nowpayments", Currency: "USDT",
					Amount: ledger.NewAmount(100), Fee: ledger.NewAmount(2), OccurredAt: t,
				})
				if err != nil {
					errs[w] = err
					return
				}
				latencies[w] = append(latencies[w], time.Since(t))
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start)
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	all := slices.Concat(latencies...)
	slices.Sort(all)
	fmt.Printf("%d worker, %d shop, trễ mạng %v: %.0f đơn/giây, một nửa xong trong %v, 99%% xong trong %v\n",
		workers, shops, delay, float64(len(all))/elapsed.Seconds(),
		all[len(all)/2].Round(100*time.Microsecond), all[len(all)*99/100].Round(100*time.Microsecond))

	wrong, err := l.CheckBooks(ctx)
	if err != nil {
		return err
	}
	if len(wrong) > 0 {
		return fmt.Errorf("sổ lệch: %v", wrong)
	}
	fmt.Printf("sổ đúng, %d đơn\n", len(all))
	return nil
}

func shopID(i int) string { return fmt.Sprintf("shop-%d", i) }

// slowConn giả lập database ở máy khác: mỗi lần gửi thì chờ thêm một chút.
type slowConn struct {
	net.Conn
	delay time.Duration
}

func (c slowConn) Write(b []byte) (int, error) {
	time.Sleep(c.delay)
	return c.Conn.Write(b)
}
