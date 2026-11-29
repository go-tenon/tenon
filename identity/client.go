package identity

import "context"

// Client 描述发起请求的客户端信息，供认证日志与登录令牌记录来源设备。
// HTTP 入口由 httpx.ClientIP 中间件自动写入 context；非 HTTP 入口或测试可用 WithClient 写入。
type Client struct {
	IP        string // 客户端 IP 地址
	UserAgent string // 客户端 User-Agent 标识
}

// clientKey 是客户端信息在 context 中的键。
type clientKey struct{}

// WithClient 将客户端信息写入 context。
func WithClient(ctx context.Context, c Client) context.Context {
	return context.WithValue(ctx, clientKey{}, c)
}

// ClientFromContext 从 context 读取客户端信息；未设置时返回零值。
func ClientFromContext(ctx context.Context) Client {
	c, _ := ctx.Value(clientKey{}).(Client)
	return c
}
