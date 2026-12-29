package ledger

import (
	"errors"
	"time"
)

// Các lỗi nghiệp vụ. Bọc thêm chi tiết bằng fmt.Errorf("...: %w", ErrX),
// bên gọi kiểm tra bằng errors.Is.
var (
	ErrInvalid             = errors.New("dữ liệu không hợp lệ")
	ErrAccountNotFound     = errors.New("không có tài khoản")
	ErrUnbalanced          = errors.New("tổng debit khác tổng credit")
	ErrInsufficientFunds   = errors.New("không đủ tiền khả dụng")
	ErrIdempotencyConflict = errors.New("cùng key nhưng khác nội dung")
	ErrTransactionNotFound = errors.New("không có giao dịch")
	ErrAlreadyReversed     = errors.New("giao dịch đã được đảo")
	ErrHoldNotFound        = errors.New("không có khoản giữ")
	ErrHoldClosed          = errors.New("khoản giữ đã đóng")
	ErrPaymentNotFound     = errors.New("không có đơn")
	ErrAlreadyRefunded     = errors.New("đơn đang hoàn hoặc đã hoàn")
)

type Direction string

const (
	Debit  Direction = "debit"
	Credit Direction = "credit"
)

func (d Direction) Opposite() Direction {
	if d == Debit {
		return Credit
	}
	return Debit
}

type AccountType string

const (
	HeldByProvider  AccountType = "held_by_provider"  // nhà cung cấp đang giữ hộ
	OurWallet       AccountType = "our_wallet"        // tiền trong ví của mình
	ProviderFeePaid AccountType = "provider_fee_paid" // phí mình trả nhà cung cấp
	ShopPending     AccountType = "shop_pending"      // nợ shop, chưa rút được
	ShopAvailable   AccountType = "shop_available"    // nợ shop, rút được
	OurFeeEarned    AccountType = "our_fee_earned"    // phí mình thu
)

// IncreasesOn cho biết ghi bên nào thì số dư của loại tài khoản này tăng.
func (t AccountType) IncreasesOn() Direction {
	switch t {
	case ShopPending, ShopAvailable, OurFeeEarned:
		return Credit
	default:
		return Debit
	}
}

// CanBeNegative: chỉ held_by_provider được âm, khi mình nợ lại nhà cung cấp
// vì hoàn tiền sau khi tiền đã về ví.
func (t AccountType) CanBeNegative() bool { return t == HeldByProvider }

// hotSlots là số ngăn của tài khoản nóng.
//
// Chỉ được tăng. Khi tăng phải thêm dòng account_balances cho ngăn mới của các tài khoản đã mở.
const hotSlots = 16

// Slots cho biết số dư của loại tài khoản này chia làm mấy ngăn.
//
// Đơn nào cũng ghi vào held_by_provider và our_fee_earned. Nếu chỉ có một dòng số dư thì
// các đơn phải xếp hàng chờ nhau, dù của shop khác nhau.
//
// Ví và tài khoản shop thì không chia, vì phải biết chắc còn đủ tiền trước khi cho tiền ra.
func (t AccountType) Slots() int {
	if t == HeldByProvider || t == OurFeeEarned {
		return hotSlots
	}
	return 1
}

const (
	OwnerPlatform = "platform"
	OwnerShop     = "shop"
	PlatformID    = "omnipay"
)

type NewAccount struct {
	Name         string
	Type         AccountType
	OwnerType    string // OwnerPlatform hoặc OwnerShop
	OwnerID      string
	ProviderCode string // chỉ có ở HeldByProvider, còn lại để ""
	Currency     string
}

type Account struct {
	ID string
	NewAccount
}

type Balance struct {
	Total     Amount
	Held      Amount
	Available Amount // Total - Held
}

// Entry là một dòng cộng trừ. Loại tiền lấy theo tài khoản.
type Entry struct {
	AccountID string
	Direction Direction
	Amount    Amount // luôn > 0, cộng hay trừ là do Direction
}

type NewTransaction struct {
	Type           string // payment_received, provider_settled, ...
	ReferenceType  string // payment, settlement, refund, payout
	ReferenceID    string
	Description    string
	IdempotencyKey string // theo nghiệp vụ, ví dụ payment:123:finished
	OccurredAt     time.Time
	Entries        []Entry

	// Slot là ngăn dùng cho các dòng của tài khoản nóng, tài khoản khác luôn dùng ngăn 0.
	// Hoàn tiền phải dùng lại ngăn của đơn gốc, nếu không ngăn khác có thể bị âm.
	Slot int
}

type Transaction struct {
	ID       string
	Replayed bool // true: key này đã ghi từ trước, lần này không ghi gì
}

type NewHold struct {
	AccountID      string
	Amount         Amount
	Reason         string // refund hoặc payout
	ReferenceID    string
	PaymentID      string // hoàn cho đơn nào, chỉ có khi Reason là refund
	IdempotencyKey string
}

const (
	HoldHolding   = "holding"
	HoldCompleted = "completed"
	HoldReleased  = "released"
)

type Hold struct {
	ID        string
	AccountID string
	PaymentID string // "" nếu là payout
	Amount    Amount
	Status    string

	// CustomerAmount là số phải gửi trả khách, gồm cả phí của mình. Chỉ StartRefund điền.
	CustomerAmount Amount
}
