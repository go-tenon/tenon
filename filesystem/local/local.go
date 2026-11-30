// Package local 把文件保存在本地目录，并以 http.Handler 公开访问。
package local

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"

	"github.com/go-tenon/tenon/v2/filesystem"
)

// Disk 是本地磁盘，实现 filesystem.Disk 和 http.Handler。
// 把它挂在 public_url 的路径上即可公开访问：mux.Handle("/storage/", disk)。
type Disk struct {
	root    *os.Root
	baseURL string
	handler http.Handler
}

var _ filesystem.Disk = (*Disk)(nil)

// Open 按 filesystem.disks.local 配置创建并打开存储目录；Private 为 true 时仅提供内部读写而不公开伺服 HTTP。
func Open(cfg filesystem.LocalConfig) (*Disk, error) {
	if cfg.IsZero() {
		return nil, errors.New("local: disk is not configured")
	}
	if err := cfg.Validate(); err != nil {
		return nil, errors.Wrap(err, "local")
	}
	if err := os.MkdirAll(cfg.Root, 0o750); err != nil {
		return nil, errors.Wrap(err, "local")
	}
	root, err := os.OpenRoot(cfg.Root)
	if err != nil {
		return nil, errors.Wrap(err, "local")
	}
	if cfg.Private {
		return &Disk{root: root, handler: http.NotFoundHandler()}, nil
	}
	u, err := url.Parse(strings.TrimSpace(cfg.PublicURL))
	if err != nil {
		_ = root.Close()
		return nil, errors.Wrap(err, "local")
	}
	prefix := strings.TrimSuffix(u.Path, "/")
	d := &Disk{root: root, baseURL: strings.TrimSuffix(u.String(), "/")}
	d.handler = http.StripPrefix(prefix, http.FileServerFS(publicFS{root.FS()}))
	return d, nil
}

// Close 释放目录句柄。
func (d *Disk) Close() error { return d.root.Close() }

// URL 返回对象的公开地址；私有磁盘始终返回空字符串。
func (d *Disk) URL(key string) string {
	if d.baseURL == "" {
		return ""
	}
	return d.baseURL + "/" + escapeKey(key)
}

// ServeHTTP 提供文件下载，不列目录，也不暴露写入中的临时文件。
//
// 文件和应用同源，类型由扩展名决定，而扩展名来自上传者提交的文件名。为了不让上传的文件在应用的源下执行脚本，
// 所有响应都带 X-Content-Type-Options: nosniff；HTML、SVG、XML、JavaScript 这类浏览器会执行脚本的类型，
// 还会加上 Content-Security-Policy: sandbox 并作为附件下载。<img> 中引用的 SVG 照常显示。
func (d *Disk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if d.baseURL == "" {
		http.NotFound(w, r)
		return
	}
	d.handler.ServeHTTP(&safeWriter{ResponseWriter: w, ext: path.Ext(r.URL.Path)}, r)
}

// safeWriter 在写出响应头之前，按内置扩展名表修正音视频等二进制 MIME 并补上安全响应头。
type safeWriter struct {
	http.ResponseWriter
	ext  string
	done bool
}

// secure 第一次调用时补上安全响应头：总是禁止嗅探类型，能在浏览器中执行的类型改为下载并加上沙箱；
// 成功响应时为缺少系统 mime.types 的音视频和图片扩展名兜底规范的 Content-Type。
func (s *safeWriter) secure(code int) {
	if s.done {
		return
	}
	s.done = true
	h := s.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	t, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	cur := strings.ToLower(strings.TrimSpace(t))
	if code < http.StatusBadRequest && s.ext != "" {
		if builtin := filesystem.ContentTypeByExt(s.ext); builtin != "" && !strings.HasPrefix(builtin, "text/") &&
			(cur == "" || cur == "application/octet-stream" || cur == "application/ogg" || cur == "audio/wave" || cur == "audio/x-wav") {
			h.Set("Content-Type", builtin)
			cur = builtin
		}
	}
	if filesystem.IsActiveType(cur) || filesystem.IsActiveExt(s.ext) {
		h.Set("Content-Security-Policy", "sandbox")
		h.Set("Content-Disposition", "attachment")
	}
}

// WriteHeader 补上安全响应头后写出状态码。
func (s *safeWriter) WriteHeader(code int) {
	s.secure(code)
	s.ResponseWriter.WriteHeader(code)
}

// Write 补上安全响应头后写出响应体。
func (s *safeWriter) Write(b []byte) (int, error) {
	s.secure(http.StatusOK)
	return s.ResponseWriter.Write(b)
}

// Unwrap 返回被包装的 ResponseWriter。
func (s *safeWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Put 写入同目录临时文件后原子重命名，失败时不发布部分内容。
func (d *Disk) Put(ctx context.Context, key, _ string, body io.Reader, _ int64) (err error) {
	if err := validKey(key); err != nil {
		return err
	}
	dir := path.Dir(key)
	if err := d.root.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp := path.Join(dir, ".tmp-"+uuid.NewString())
	f, err := d.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = d.root.Remove(tmp)
		}
	}()
	if _, err = io.Copy(f, ctxReader{ctx, body}); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return d.root.Rename(tmp, key)
}

// Open 打开对象，调用方负责关闭。
func (d *Disk) Open(_ context.Context, key string) (io.ReadCloser, error) {
	if err := validKey(key); err != nil {
		return nil, err
	}
	return d.root.Open(key)
}

// Stat 返回对象大小。
func (d *Disk) Stat(_ context.Context, key string) (filesystem.Object, error) {
	if err := validKey(key); err != nil {
		return filesystem.Object{}, err
	}
	info, err := d.root.Stat(key)
	if err != nil {
		return filesystem.Object{}, err
	}
	if !info.Mode().IsRegular() {
		return filesystem.Object{}, fs.ErrNotExist
	}
	return filesystem.Object{Size: info.Size()}, nil
}

// Delete 删除对象，不存在视为成功。
func (d *Disk) Delete(_ context.Context, key string) error {
	if err := validKey(key); err != nil {
		return err
	}
	if err := d.root.Remove(key); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// validKey 检查 key 是合法的相对路径，不含反斜杠和空字符。
func validKey(key string) error {
	if !fs.ValidPath(key) || key == "." || strings.ContainsAny(key, "\\\x00") {
		return errors.Wrapf(filesystem.ErrInvalid, "invalid key %q", key)
	}
	return nil
}

// escapeKey 按路径段转义 key，用于地址。
func escapeKey(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// publicFS 只公开普通文件：目录和以点开头的文件（写入中的临时文件）都视为不存在。
type publicFS struct{ fs.FS }

// Open 打开文件 name，以点开头的文件视为不存在。
func (p publicFS) Open(name string) (fs.File, error) {
	if strings.HasPrefix(path.Base(name), ".") && name != "." {
		return nil, fs.ErrNotExist
	}
	f, err := p.FS.Open(name)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || info.IsDir() {
		_ = f.Close()
		return nil, fs.ErrNotExist
	}
	return f, nil
}

// ctxReader 在 ctx 取消后停止读取。
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

// Read 在 ctx 未取消时从 r 读取。
func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
