package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// Keep the upstream outcome distinct from the HTTP status sent to a player.
func sourceFailure(err error) string {
	switch e := err.(type) {
	case upstreamTimeout:
		switch e.phase {
		case upstreamHeaders:
			return "等待响应超时"
		case upstreamBody:
			return "下载超时"
		case upstreamQueue:
			return "排队超时"
		case upstreamSending:
			return "发送超时"
		default:
			return "连接超时"
		}
	case upstreamStatus:
		if e == http.StatusTooManyRequests {
			return "上游限流"
		}
		return "上游 HTTP " + strconv.Itoa(int(e))
	case upstreamCode:
		return "上游报错"
	case upstreamBodyTooLarge:
		return "响应过大"
	case invalidComments:
		return "弹幕数据异常"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "查询超时"
	}
	return ""
}

// commentRead belongs to one /comment request. Do not change the shared HTTP
// client or a source's concurrency limit while a slow request is in progress.
type commentRead struct {
	budget time.Duration
	fields []any
}

func (c sourceClient) commentRead(ctx context.Context, singleSource bool) *commentRead {
	remaining := max(0, remainingAggregateBudget(ctx))
	budget := min(sourceHTTPTimeout, remaining)
	if singleSource {
		// No second source to protect. Leave time to decode the response and
		// report its actual timeout phase before the aggregate deadline.
		budget = remaining - min(150*time.Millisecond, remaining/20)
	}
	if c.client != nil && c.client.Timeout > 0 {
		budget = min(budget, c.client.Timeout)
	}
	return &commentRead{budget: budget}
}

func (r *commentRead) headers(elapsed, sent time.Duration, status int) {
	// The last successful write is used for redirects or a reused connection.
	if sent >= 0 && sent <= elapsed {
		r.fields = append(r.fields, "sendMs", sent.Milliseconds(), "waitHeadersMs", (elapsed - sent).Milliseconds())
	} else {
		r.fields = append(r.fields, "untilHeadersMs", elapsed.Milliseconds())
	}
	if status > 0 {
		r.fields = append(r.fields, "upstreamStatus", status)
	}
}

func (r *commentRead) trace(ctx context.Context, event, message string, fields ...any) {
	trace(ctx, event, message, append(fields, r.fields...)...)
}
