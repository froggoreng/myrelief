FROM golang:1.22-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/myrelief-api ./cmd/api

FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata
ENV TZ=Asia/Kuala_Lumpur

WORKDIR /app
COPY --from=builder /out/myrelief-api /app/myrelief-api

EXPOSE 8080
USER nobody:nobody

ENTRYPOINT ["/app/myrelief-api"]
