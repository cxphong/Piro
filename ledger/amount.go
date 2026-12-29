package ledger

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math/big"
)

// Amount là số tiền nguyên theo đơn vị nhỏ nhất, không bao giờ dùng float.
// USDT trên Tron có 6 số lẻ, nên 1 USDT = 1000000.
// Giá trị không đổi sau khi tạo: Add, Sub, Neg đều trả về số mới.
type Amount struct{ i *big.Int }

func NewAmount(n int64) Amount { return Amount{big.NewInt(n)} }

func ParseAmount(s string) (Amount, error) {
	i, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return Amount{}, fmt.Errorf("số tiền %q không phải số nguyên", s)
	}
	return Amount{i}, nil
}

func (a Amount) big() *big.Int {
	if a.i == nil {
		return new(big.Int)
	}
	return a.i
}

func (a Amount) Add(b Amount) Amount { return Amount{new(big.Int).Add(a.big(), b.big())} }
func (a Amount) Sub(b Amount) Amount { return Amount{new(big.Int).Sub(a.big(), b.big())} }
func (a Amount) Neg() Amount         { return Amount{new(big.Int).Neg(a.big())} }
func (a Amount) Cmp(b Amount) int    { return a.big().Cmp(b.big()) } // -1, 0, 1
func (a Amount) Sign() int           { return a.big().Sign() }       // -1, 0, 1
func (a Amount) String() string      { return a.big().String() }

// Trong JSON, số tiền là chuỗi như "100", vì nhiều ngôn ngữ đọc số JSON thành float.
func (a Amount) MarshalJSON() ([]byte, error) { return json.Marshal(a.String()) }

func (a *Amount) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("số tiền phải là chuỗi, ví dụ \"100\"")
	}
	p, err := ParseAmount(s)
	if err != nil {
		return err
	}
	*a = p
	return nil
}

// Value và Scan để dùng Amount thẳng trong câu SQL với cột numeric.
func (a Amount) Value() (driver.Value, error) { return a.String(), nil }

func (a *Amount) Scan(src any) error {
	var s string
	switch v := src.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	case int64:
		*a = NewAmount(v)
		return nil
	default:
		return fmt.Errorf("không đọc được số tiền từ %T", src)
	}
	p, err := ParseAmount(s)
	if err != nil {
		return err
	}
	*a = p
	return nil
}
