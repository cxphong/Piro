FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /ledger ./cmd/ledger

FROM alpine:3.22
COPY --from=build /ledger /usr/local/bin/ledger
USER nobody
EXPOSE 8090
# migrate chạy lại nhiều lần không sao, bảng đã có thì bỏ qua
CMD ["sh", "-c", "ledger migrate && exec ledger"]
