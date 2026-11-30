package filesystem

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
)

// Config 是 filesystem 配置段：上传限制和磁盘配置。
//
//	filesystem:
//	  default_disk: local
//	  max_upload_size: 1GiB
//	  temp_ttl: 24h
//	  disks:
//	    local: {root: storage/files, public_url: /storage}
//	    s3: {bucket: blog-files, public_url: https://cdn.example.com}
type Config struct {
	DefaultDisk   string        `yaml:"default_disk"`    // 默认磁盘：local 或 s3
	PrivateDisk   string        `yaml:"private_disk"`    // 可选的私有磁盘：local_private 或 s3_private
	MaxUploadSize ByteSize      `yaml:"max_upload_size"` // 单个文件的最大声明大小
	TempTTL       time.Duration `yaml:"temp_ttl"`        // 未确认文件多久后被 Cleanup 回收
	Disks         DisksConfig   `yaml:"disks"`           // 只需填写用到的磁盘
}

// DisksConfig 是各磁盘的配置。没有填写的磁盘保持零值，表示不使用。
type DisksConfig struct {
	Local        LocalConfig `yaml:"local"`
	S3           S3Config    `yaml:"s3"`
	LocalPrivate LocalConfig `yaml:"local_private"`
	S3Private    S3Config    `yaml:"s3_private"`
}

// LocalConfig 是本地磁盘（filesystem/local）的配置。
type LocalConfig struct {
	Root      string `yaml:"root"`       // 存储目录，由应用独占
	PublicURL string `yaml:"public_url"` // 公开访问基址，绝对 URL 或以 / 开头的路径；Private 为 true 时留空
	Private   bool   `yaml:"private"`    // 为 true 时表示私有磁盘，不公开访问
}

// S3Config 是 S3 磁盘（filesystem/s3）的配置。未提供静态密钥时使用 AWS 默认凭证链。
type S3Config struct {
	Bucket    string `yaml:"bucket"`
	Region    string `yaml:"region"`
	Endpoint  string `yaml:"endpoint"`   // S3 兼容服务的 API 地址，AWS 留空
	PathStyle bool   `yaml:"path_style"` // 使用 path-style 访问桶，MinIO 等通常需要
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"secret_key"`
	PublicURL string `yaml:"public_url"` // 公开访问基址（CDN 或桶域名）；Private 为 true 时留空
	Private   bool   `yaml:"private"`    // 为 true 时表示私有桶，不公开访问
}

// SetDefaults 填充默认值：local 磁盘、1GiB、24h。
func (c *Config) SetDefaults() {
	*c = Config{DefaultDisk: "local", MaxUploadSize: GiB, TempTTL: 24 * time.Hour}
}

// Validate 检查上传限制，并要求默认磁盘与私有磁盘（若设置）已在 disks 下配置。各磁盘配置自己校验。
func (c Config) Validate() error {
	configured := map[string]bool{
		"local":         !c.Disks.Local.IsZero(),
		"s3":            !c.Disks.S3.IsZero(),
		"local_private": !c.Disks.LocalPrivate.IsZero(),
		"s3_private":    !c.Disks.S3Private.IsZero(),
	}
	var errs []error
	if strings.TrimSpace(c.DefaultDisk) != "" && !configured[c.DefaultDisk] {
		errs = append(errs, errors.Newf("default_disk %q must be configured under disks", c.DefaultDisk))
	}
	if strings.TrimSpace(c.PrivateDisk) != "" && !configured[c.PrivateDisk] {
		errs = append(errs, errors.Newf("private_disk %q must be configured under disks", c.PrivateDisk))
	}
	if err := c.validateLimits(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// validateLimits 检查与磁盘无关的上传限制，New 只依赖这部分。
func (c Config) validateLimits() error {
	var errs []error
	if strings.TrimSpace(c.DefaultDisk) == "" {
		errs = append(errs, errors.New("default_disk is required"))
	}
	if c.MaxUploadSize <= 0 || c.MaxUploadSize > maxObjectSize {
		errs = append(errs, errors.New("max_upload_size must be between 1B and 5TiB"))
	}
	if c.TempTTL < time.Minute {
		errs = append(errs, errors.New("temp_ttl must be at least 1m"))
	}
	return errors.Join(errs...)
}

// IsZero 报告本地磁盘是否未配置。
func (c LocalConfig) IsZero() bool { return c == LocalConfig{} }

// Validate 检查目录和公开基址；未配置时跳过。私有磁盘禁止设置公开基址。
func (c LocalConfig) Validate() error {
	if c.IsZero() {
		return nil
	}
	var errs []error
	if strings.TrimSpace(c.Root) == "" {
		errs = append(errs, errors.New("root is required"))
	}
	if c.Private {
		if strings.TrimSpace(c.PublicURL) != "" {
			errs = append(errs, errors.New("private local disk must not set public_url"))
		}
		return errors.Join(errs...)
	}
	u, err := url.Parse(strings.TrimSpace(c.PublicURL))
	if err != nil || c.PublicURL == "" || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme == "" && (u.Host != "" || !strings.HasPrefix(u.Path, "/"))) ||
		(u.Scheme != "" && !httpURL(c.PublicURL)) {
		errs = append(errs, errors.New("public_url must be an http(s) URL or a path starting with /"))
	}
	return errors.Join(errs...)
}

// IsZero 报告 S3 磁盘是否未配置。
func (c S3Config) IsZero() bool { return c == S3Config{} }

// Validate 检查桶、公开基址、端点和静态凭证；未配置时跳过。私有磁盘禁止设置公开基址。
func (c S3Config) Validate() error {
	if c.IsZero() {
		return nil
	}
	var errs []error
	if strings.TrimSpace(c.Bucket) == "" {
		errs = append(errs, errors.New("bucket is required"))
	}
	if c.Private {
		if strings.TrimSpace(c.PublicURL) != "" {
			errs = append(errs, errors.New("private s3 disk must not set public_url"))
		}
	} else if !httpURL(c.PublicURL) {
		errs = append(errs, errors.New("public_url must be an http(s) URL"))
	}
	if c.Endpoint != "" && !httpURL(c.Endpoint) {
		errs = append(errs, errors.New("endpoint must be an http(s) URL"))
	}
	if (c.AccessKey == "") != (c.SecretKey == "") {
		errs = append(errs, errors.New("access_key and secret_key must be set together"))
	}
	return errors.Join(errs...)
}

// httpURL 报告 raw 是否是没有查询参数和片段的 http(s) 地址。
func httpURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.RawQuery == "" && u.Fragment == ""
}

// originOf 返回 http(s) 地址的 scheme://host，相对路径或无效地址返回空字符串。
func originOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// MediaOrigin 返回 S3 磁盘对应的浏览器可访问源（依次取 PublicURL、Endpoint 或 AWS 桶标准域名）。
func (c S3Config) MediaOrigin() string {
	if o := originOf(c.PublicURL); o != "" {
		return o
	}
	if o := originOf(c.Endpoint); o != "" {
		return o
	}
	if c.Bucket != "" && c.Region != "" {
		return "https://" + c.Bucket + ".s3." + c.Region + ".amazonaws.com"
	}
	return ""
}

// UploadOrigin 返回浏览器客户端直传该 S3 磁盘时实际请求的对象存储 API 源（scheme://host）。
// 未配置桶时返回空字符串；优先使用自定义 Endpoint（虚拟主机样式时拼上桶名前缀），否则使用 AWS 标准域名。
func (c S3Config) UploadOrigin() string {
	if c.Bucket == "" {
		return ""
	}
	if o := originOf(c.Endpoint); o != "" {
		if c.PathStyle {
			return o
		}
		u, _ := url.Parse(o)
		return u.Scheme + "://" + c.Bucket + "." + u.Host
	}
	if c.Region != "" {
		if c.PathStyle {
			return "https://s3." + c.Region + ".amazonaws.com"
		}
		return "https://" + c.Bucket + ".s3." + c.Region + ".amazonaws.com"
	}
	return ""
}

// MediaOrigins 返回配置中全部磁盘的外部媒体来源（scheme://host，已去重），供内容安全策略（CSP）的 img-src / media-src 使用。
func (c Config) MediaOrigins() []string {
	candidates := []string{
		originOf(c.Disks.Local.PublicURL),
		c.Disks.S3.MediaOrigin(),
		c.Disks.S3Private.MediaOrigin(),
	}
	var out []string
	for _, o := range candidates {
		if o != "" && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out
}

// UploadOrigins 返回配置中全部 S3 磁盘的客户端直传目标源（scheme://host，已去重），供内容安全策略（CSP）的 connect-src 使用。
func (c Config) UploadOrigins() []string {
	candidates := []string{
		c.Disks.S3.UploadOrigin(),
		c.Disks.S3Private.UploadOrigin(),
	}
	var out []string
	for _, o := range candidates {
		if o != "" && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out
}

// ByteSize 是字节数，配置中可写 1048576、512KiB、16MiB、1GiB 或 1TiB。
type ByteSize int64

// 字节数的单位。
const (
	KiB ByteSize = 1 << (10 * (iota + 1))
	MiB
	GiB
	TiB
)

var byteUnits = []struct {
	suffix string
	size   ByteSize
}{{"TiB", TiB}, {"GiB", GiB}, {"MiB", MiB}, {"KiB", KiB}, {"B", 1}}

// UnmarshalText 解析整数字节数或带二进制单位的写法。
func (b *ByteSize) UnmarshalText(text []byte) error {
	s := strings.TrimSpace(string(text))
	unit := ByteSize(1)
	for _, u := range byteUnits {
		if n, ok := strings.CutSuffix(s, u.suffix); ok {
			s, unit = strings.TrimSpace(n), u.size
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || ByteSize(n) > ByteSize(1<<62)/unit {
		return errors.Newf("invalid byte size %q, use e.g. 512MiB or 1GiB", text)
	}
	*b = ByteSize(n) * unit
	return nil
}

// String 返回能整除的最大单位写法，例如 1GiB。
func (b ByteSize) String() string {
	for _, u := range byteUnits {
		if b != 0 && b%u.size == 0 {
			return strconv.FormatInt(int64(b/u.size), 10) + u.suffix
		}
	}
	return "0B"
}

// MarshalText 与 UnmarshalText 对称，便于打印配置。
func (b ByteSize) MarshalText() ([]byte, error) { return []byte(b.String()), nil }
