package oauthserver

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/go-chi/chi/v5"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/logging"
	"github.com/go-tenon/tenon/v2/mcpx"
	"github.com/go-tenon/tenon/v2/outbound"
)

// 授权请求本身有问题、留在本站显示的错误：授权端点把错误码交给同意页（ConsentURL?error=…），同意页的接口返回 422。
var (
	// ErrInvalidClient 表示 client_id 不是预先登记的客户端，也取不回有效的客户端元数据文档。
	ErrInvalidClient = errorx.Define(errorx.InvalidArgument, "oauth.invalid_client")
	// ErrInvalidRedirect 表示 redirect_uri 缺失或不是客户端登记的回调地址。
	ErrInvalidRedirect = errorx.Define(errorx.InvalidArgument, "oauth.invalid_redirect_uri")
)

// 端点的路径，相对于 Routes 挂载的路由，也就是 Issuer 的路径。
const (
	AuthorizePath = "/oauth/authorize"
	TokenPath     = "/oauth/token"
	RevokePath    = "/oauth/revoke"
)

// 默认值。
const (
	DefaultCodeTTL          = 10 * time.Minute
	DefaultTokenLifetime    = 365 * 24 * time.Hour
	DefaultTokenIdleTimeout = 30 * 24 * time.Hour
	// MetadataTimeout 是 Options.HTTPClient 为 nil 时取回客户端元数据文档的超时。
	MetadataTimeout = 5 * time.Second
)

// Scope 是客户端可以申请的一个范围，通常是权限目录中的一项权限，Description 显示在同意页上。
type Scope struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Options 是 New 的选项。
type Options struct {
	Issuer              string        // 授权服务器的标识，也是各端点的地址前缀，例如 https://blog.example.com。必须是不带查询参数的 https 地址（本机开发可以用 http://localhost）。应用部署在路径之下时带上路径，例如 https://example.com/blog：Routes 挂在这个路径上，元数据仍然在域名的根上，见 MetadataPath。
	Resources           []string      // 令牌可以用于的资源，例如 MCP 服务的地址 https://blog.example.com/mcp。授权请求的 resource 参数必须是其中之一；只有一个时可以省略。为空时只接受应用自己的客户端（Client.FirstParty），与 Scopes 同时为空或同时设置。
	Scopes              []Scope       // 客户端可以申请的范围，与 Resources 同时设置。客户端不传 scope 时申请全部范围。
	Clients             []Client      // 预先登记的客户端。https 地址形式的 client_id 即来即用，按 Client ID Metadata Document 取回。
	ConsentURL          string        // 单页应用中同意页的地址，必须设置，例如 /oauth/consent，也可以是完整的 https 地址。授权端点校验请求后跳到这里，附上 request 参数；请求无法跳回客户端时附上 error 参数（错误码，例如 oauth.invalid_client）。同意页用 Register 注册的接口读取请求、提交用户的选择。
	DynamicRegistration bool          // 开启动态客户端注册（RFC 7591，POST /oauth/register）。MCP 客户端优先使用 Client ID Metadata Document，需要兼容只支持注册的客户端时开启；注册接口是公开的，要为它限流，并定时调用 CleanupClients
	TokenLifetime       time.Duration // 令牌的最长有效期，到期后客户端重新授权；不大于 0 时为 DefaultTokenLifetime
	TokenIdleTimeout    time.Duration // 令牌的最长空闲时间，到期后客户端重新授权；不大于 0 时为 DefaultTokenIdleTimeout
	HTTPClient          *http.Client  // 取回客户端元数据文档，nil 时使用 outbound.New 创建的客户端（拒绝内网地址），超时为 MetadataTimeout。
	Logger              *slog.Logger  // 记录签发令牌和取回元数据失败，nil 表示 slog.Default()。
}

// Server 是 OAuth 2.1 授权服务器：用户在单页应用的同意页上同意后，为第三方客户端签发 apitoken 的 OAuth 令牌，
// 为应用自己的客户端（Client.FirstParty）签发登录 token。可以并发使用。
type Server struct {
	db       bun.IDB
	tokens   *apitoken.Store
	opts     Options
	issuer   string
	scopes   map[string]Scope
	clients  map[string]Client
	http     *http.Client
	logger   *slog.Logger
	metadata []byte
}

// New 创建授权服务器，db 必须已执行 Migrations 的迁移，tokens 签发和撤销令牌。选项不合法时 panic。
func New(db bun.IDB, tokens *apitoken.Store, opts Options) *Server {
	if db == nil || tokens == nil {
		panic("oauthserver: nil database or token store")
	}
	if err := validate(opts); err != nil {
		panic(errors.Wrap(err, "oauthserver"))
	}
	s := &Server{
		db: db, tokens: tokens, opts: opts,
		issuer:  strings.TrimSuffix(opts.Issuer, "/"),
		scopes:  map[string]Scope{},
		clients: map[string]Client{},
		http:    opts.HTTPClient,
		logger:  logging.Or(opts.Logger).With(logging.AttrComponent, "oauth"),
	}
	for _, sc := range opts.Scopes {
		s.scopes[sc.Name] = sc
	}
	for _, c := range opts.Clients {
		s.clients[c.ID] = c
	}
	if s.http == nil {
		s.http = outbound.New(outbound.Options{Timeout: MetadataTimeout})
	}
	if s.opts.TokenLifetime <= 0 {
		s.opts.TokenLifetime = DefaultTokenLifetime
	}
	if s.opts.TokenIdleTimeout <= 0 {
		s.opts.TokenIdleTimeout = DefaultTokenIdleTimeout
	}
	s.metadata = s.encodeMetadata()
	return s
}

// consentURL 报告 raw 是本站的路径或 https 地址（本机开发可以用 http://localhost）。
func consentURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || raw == "" || u.Fragment != "" {
		return false
	}
	if u.Scheme == "" && u.Host == "" {
		return strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, "//")
	}
	return u.Host != "" && isSecureOrLoopback(u)
}

// isSecureOrLoopback 报告 URL 是否使用 https 或本机回环地址的 http。
func isSecureOrLoopback(u *url.URL) bool {
	return u.Scheme == "https" || (u.Scheme == "http" && loopback(u.Hostname()))
}

// validate 校验选项，返回第一个不合法之处。
func validate(opts Options) error {
	u, err := url.Parse(opts.Issuer)
	switch {
	case err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil:
		return errors.Newf("issuer %q must be a URL such as https://blog.example.com, without query or fragment", opts.Issuer)
	case !isSecureOrLoopback(u):
		return errors.Newf("issuer %q must use https", opts.Issuer)
	case (len(opts.Resources) == 0) != (len(opts.Scopes) == 0):
		return errors.New("resources and scopes go together: set both for third-party clients, or neither when only first-party clients sign in")
	case len(opts.Resources) == 0 && !slices.ContainsFunc(opts.Clients, func(c Client) bool { return c.FirstParty }):
		return errors.New("at least one resource is required, unless a first-party client is registered")
	case len(opts.Resources) == 0 && opts.DynamicRegistration:
		return errors.New("dynamic registration needs resources and scopes")
	case !consentURL(opts.ConsentURL):
		return errors.Newf("consent URL %q must be a path such as /oauth/consent or an https URL", opts.ConsentURL)
	}
	for _, r := range opts.Resources {
		if err := (mcpx.Resource{URL: r, AuthorizationServers: []string{opts.Issuer}}).Validate(); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, sc := range opts.Scopes {
		if sc.Name == "" || strings.ContainsAny(sc.Name, " \t\r\n\"\\") || seen[sc.Name] {
			return errors.Newf("invalid or duplicate scope %q", sc.Name)
		}
		seen[sc.Name] = true
	}
	for _, c := range opts.Clients {
		if c.ID == "" || metadataURL(c.ID) || strings.HasPrefix(c.ID, registeredPrefix) || len(c.RedirectURIs) == 0 {
			return errors.Newf("pre-registered client %q needs a non-URL ID and redirect URIs", c.ID)
		}
	}
	return nil
}

// Routes 注册授权服务器的端点。r 是 Issuer 的路径上的路由：Issuer 没有路径时是根路由，
// 例如 https://example.com/blog 时是 router.Route("/blog", srv.Routes) 中的路由。
// 元数据由 Metadata 挂在域名的根上，同意页的接口由 Register 注册在 API 上。
//
//	GET  /oauth/authorize  校验授权请求，跳到 Options.ConsentURL
//	POST /oauth/token      授权码换令牌
//	POST /oauth/revoke     撤销令牌（RFC 7009）
//	POST /oauth/register   动态客户端注册（RFC 7591），Options.DynamicRegistration 为 true 时
func (s *Server) Routes(r chi.Router) {
	cors := httpx.CORS(httpx.DefaultCORSConfig())
	r.Get(AuthorizePath, s.authorize)
	r.With(cors).Post(TokenPath, s.token)
	r.With(cors).Post(RevokePath, s.revoke)
	r.With(cors).Options(TokenPath, func(http.ResponseWriter, *http.Request) {})
	r.With(cors).Options(RevokePath, func(http.ResponseWriter, *http.Request) {})
	if s.opts.DynamicRegistration {
		r.With(cors).Post(RegisterPath, s.register)
		r.With(cors).Options(RegisterPath, func(http.ResponseWriter, *http.Request) {})
	}
}

// Resource 返回 resource 作为受保护资源的信息，交给 mcpx.HandlerOptions.Resource 和 mcpx.ResourceMetadata。
// resource 不在 Options.Resources 中时 panic。
func (s *Server) Resource(resource string) mcpx.Resource {
	for _, r := range s.opts.Resources {
		if r == resource {
			return mcpx.Resource{URL: resource, AuthorizationServers: []string{s.issuer}, Scopes: s.scopeNames()}
		}
	}
	panic("oauthserver: unknown resource " + resource)
}

// scopeNames 返回支持的范围的名称。
func (s *Server) scopeNames() []string {
	names := make([]string, len(s.opts.Scopes))
	for i, sc := range s.opts.Scopes {
		names[i] = sc.Name
	}
	return names
}

// encodeMetadata 返回授权服务器的元数据文档（RFC 8414）。
func (s *Server) encodeMetadata() []byte {
	meta := map[string]any{
		"issuer":                                         s.issuer,
		"authorization_endpoint":                         s.issuer + AuthorizePath,
		"token_endpoint":                                 s.issuer + TokenPath,
		"revocation_endpoint":                            s.issuer + RevokePath,
		"scopes_supported":                               s.scopeNames(),
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"client_id_metadata_document_supported":          len(s.opts.Resources) > 0,
		"authorization_response_iss_parameter_supported": true,
	}
	if s.opts.DynamicRegistration {
		meta["registration_endpoint"] = s.issuer + RegisterPath
	}
	data, err := json.Marshal(meta)
	if err != nil {
		panic(errors.Wrap(err, "oauthserver: encode metadata"))
	}
	return data
}

// MetadataPath 返回授权服务器元数据（RFC 8414）的路径：在 Issuer 的路径前插入 /.well-known/oauth-authorization-server，
// 例如 https://blog.example.com 得到 /.well-known/oauth-authorization-server，
// https://example.com/blog 得到 /.well-known/oauth-authorization-server/blog。它总在域名的根上，
// 与 mcpx.Resource.MetadataPath 相同：应用部署在路径之下时，反向代理要把它转发给应用。
func (s *Server) MetadataPath() string {
	u, _ := url.Parse(s.issuer)
	return "/.well-known/oauth-authorization-server" + u.Path
}

// Metadata 返回授权服务器元数据的处理器，允许跨域读取，挂在 MetadataPath 上：
//
//	router.Handle(srv.MetadataPath(), srv.Metadata())
func (s *Server) Metadata() http.Handler {
	return httpx.CORS(httpx.DefaultCORSConfig())(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.metadata)
	}))
}

// Cleanup 返回删除 db 中过期授权码的清理函数，每次最多删除 limit 个，返回删除个数，
// 可以直接交给 schedule.Cleanup。db 为 nil 时 panic。
func Cleanup(db bun.IDB) func(ctx context.Context, limit int) (int, error) {
	if db == nil {
		panic("oauthserver: nil database")
	}
	return func(ctx context.Context, limit int) (int, error) {
		if limit <= 0 {
			return 0, errors.New("oauthserver: cleanup limit must be positive")
		}
		expired := db.NewSelect().Model((*code)(nil)).Column("code_hash").
			Where("expires_at <= ?", time.Now().UTC()).OrderExpr("expires_at").Limit(int64(limit))
		res, err := db.NewDelete().Model((*code)(nil)).Where("code_hash IN (?)", expired).Exec(ctx)
		if err != nil {
			return 0, errors.Wrap(err, "oauthserver: cleanup")
		}
		n, err := res.RowsAffected()
		return int(n), errors.Wrap(err, "oauthserver: cleanup")
	}
}

// Cleanup 删除最多 limit 个过期的授权码，返回删除的个数。由应用定时调用。
func (s *Server) Cleanup(ctx context.Context, limit int) (int, error) {
	return Cleanup(s.db)(ctx, limit)
}

// Erase 在 db 中删除主体 ref 尚未换取令牌的授权码，用于注销账号；它的令牌由 apitoken.Erase 删除。
// db 通常是注销所在的事务，签名与 privacy.Source 的 Erase 相同。
func Erase(ctx context.Context, db bun.IDB, ref identity.Ref) error {
	if err := ref.Validate(); err != nil {
		return errors.Wrap(err, "oauthserver")
	}
	_, err := db.NewDelete().Model((*code)(nil)).
		Where("subject_type = ? AND subject_id = ?", ref.Type, ref.ID).Exec(ctx)
	return errors.Wrap(err, "oauthserver: erase")
}

//go:embed migrations
var migrationFiles embed.FS

// Migrations 返回授权码表 oauth_codes 和动态注册客户端表 oauth_clients 的迁移，供应用发布。令牌保存在 apitoken 的表中。
func Migrations() fs.FS {
	f, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		panic(err)
	}
	return f
}
