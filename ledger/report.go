package ledger

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// ReportRow là một dòng trong báo cáo của bên ngoài.
type ReportRow struct {
	Kind   string // payment, settlement, refund, payout
	ID     string // cùng mã với sổ: mã đơn, mã đợt tiền về, mã hoàn, mã trả shop
	Amount Amount // luôn > 0
}

// ReadReport đọc báo cáo CSV có đúng ba cột: kind,id,amount.
//
// Sai một dòng là từ chối cả file. Bỏ qua dòng lỗi thì đối soát sẽ kết luận dựa trên báo cáo thiếu.
func ReadReport(r io.Reader) ([]ReportRow, error) {
	in := csv.NewReader(r)
	in.FieldsPerRecord = 3
	header, err := in.Read()
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: báo cáo trống", ErrInvalid)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: báo cáo: %w", ErrInvalid, err)
	}
	header[0] = strings.TrimPrefix(header[0], "\ufeff") // Excel hay thêm dấu này ở đầu file
	if !slices.Equal(header, []string{"kind", "id", "amount"}) {
		return nil, fmt.Errorf("%w: dòng đầu phải là kind,id,amount, đang là %q", ErrInvalid, header)
	}
	var out []ReportRow
	for {
		f, err := in.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: báo cáo: %w", ErrInvalid, err)
		}
		line, _ := in.FieldPos(0)
		amount, err := ParseAmount(f[2])
		if err != nil || amount.Sign() <= 0 || f[1] == "" {
			return nil, fmt.Errorf("%w: báo cáo dòng %d: cần mã và số tiền nguyên lớn hơn 0", ErrInvalid, line)
		}
		out = append(out, ReportRow{Kind: f[0], ID: f[1], Amount: amount})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: báo cáo không có dòng nào", ErrInvalid)
	}
	return out, nil
}
