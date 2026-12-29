package ledger

import "fmt"

// Luật ghi sổ: việc nào thì ghi những dòng nào. Các hàm này không đụng database,
// nên test bằng unit test rất nhanh.
//
// Ví dụ xuyên suốt: đơn 100, phí của mình 2, phí nhà cung cấp 1.
// Dòng có số tiền 0 thì bỏ, vì sổ không nhận số 0.

// Book là bộ tài khoản dùng cho một shop, một nhà cung cấp, một loại tiền.
type Book struct {
	HeldByProvider  string
	OurWallet       string
	ProviderFeePaid string
	OurFeeEarned    string
	ShopPending     string
	ShopAvailable   string
}

// paymentReceived: khách trả xong, tiền còn ở nhà cung cấp.
//
// Debit held_by_provider 100. Credit shop_pending 98, our_fee_earned 2.
// Phí âm, hoặc phí từ bằng số tiền trở lên, thì ErrInvalid.
func paymentReceived(b Book, amount, fee Amount) ([]Entry, error) {
	if err := checkFee(amount, fee); err != nil {
		return nil, err
	}
	return lines(
		line(b.HeldByProvider, Debit, amount),
		line(b.ShopPending, Credit, amount.Sub(fee)),
		line(b.OurFeeEarned, Credit, fee),
	), nil
}

// providerSettled: nhà cung cấp chuyển tiền về ví sau khi trừ phí.
//
// Debit our_wallet 99, provider_fee_paid 1. Credit held_by_provider 100.
func providerSettled(b Book, gross, providerFee Amount) ([]Entry, error) {
	if err := checkFee(gross, providerFee); err != nil {
		return nil, err
	}
	return lines(
		line(b.OurWallet, Debit, gross.Sub(providerFee)),
		line(b.ProviderFeePaid, Debit, providerFee),
		line(b.HeldByProvider, Credit, gross),
	), nil
}

// shopFundsReleased: tiền đã về nên cho shop rút.
//
// Debit shop_pending 98. Credit shop_available 98.
func shopFundsReleased(b Book, net Amount) ([]Entry, error) {
	return lines(line(b.ShopPending, Debit, net), line(b.ShopAvailable, Credit, net)), nil
}

// refundCompleted: đã hoàn đủ 100 cho khách, mình trả lại cả phí 2.
//
//   - from là phần tiền của shop đang giữ: shop_pending nếu chưa mở, shop_available nếu đã mở.
//   - paidBy là nơi tiền thật sự rời đi: held_by_provider nếu nhà cung cấp tự hoàn, our_wallet nếu mình gửi từ ví.
//
// Debit from 98, our_fee_earned 2. Credit paidBy 100.
func refundCompleted(b Book, from, paidBy string, amount, fee Amount) ([]Entry, error) {
	if err := checkFee(amount, fee); err != nil {
		return nil, err
	}
	return lines(
		line(from, Debit, amount.Sub(fee)),
		line(b.OurFeeEarned, Debit, fee),
		line(paidBy, Credit, amount),
	), nil
}

// shopPaidOut: đã gửi tiền cho shop và đủ xác nhận.
//
// Debit shop_available 98. Credit our_wallet 98.
func shopPaidOut(b Book, amount Amount) ([]Entry, error) {
	return lines(line(b.ShopAvailable, Debit, amount), line(b.OurWallet, Credit, amount)), nil
}

func checkFee(amount, fee Amount) error {
	if fee.Sign() < 0 || fee.Cmp(amount) >= 0 {
		return fmt.Errorf("%w: phí %s trên số tiền %s", ErrInvalid, fee, amount)
	}
	return nil
}

func line(accountID string, d Direction, a Amount) Entry { return Entry{accountID, d, a} }

// lines gom các dòng lại và bỏ dòng có số tiền 0.
func lines(all ...Entry) []Entry {
	var out []Entry
	for _, e := range all {
		if e.Amount.Sign() != 0 {
			out = append(out, e)
		}
	}
	return out
}
