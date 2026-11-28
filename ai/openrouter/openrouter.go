// Package openrouter 通过 OpenRouter 生成图片、合成语音、识别语音、计算向量、重排和决策。
//
// 语音、向量和重排使用与 ai/openai 相同的接口；图片使用 OpenRouter 自己的 /images 接口，
// 按宽高比例指定大小；决策使用 ai/systemone 的 System One 格式。
package openrouter

import (
	"context"
	"encoding/base64"
	"net/http"

	"github.com/cockroachdb/errors"

	"github.com/go-tenon/tenon/v2/ai"
	"github.com/go-tenon/tenon/v2/ai/openai"
	"github.com/go-tenon/tenon/v2/ai/systemone"
)

const defaultBaseURL = "https://openrouter.ai/api/v1"

// Client 是 OpenRouter 上的一个模型，实现 ai.Imager、ai.Speaker、ai.Transcriber、ai.Embedder、ai.Reranker 和 ai.Decider。
// 创建 Client 不访问网络，可以每次请求时按当时的配置创建。
type Client struct {
	*openai.Client
}

var (
	_ ai.Imager      = (*Client)(nil)
	_ ai.Speaker     = (*Client)(nil)
	_ ai.Transcriber = (*Client)(nil)
	_ ai.Embedder    = (*Client)(nil)
	_ ai.Reranker    = (*Client)(nil)
	_ ai.Decider     = (*Client)(nil)
)

// Option 是 New 的选项。
type Option func(*options)

// options 保存构造 Client 时的选项。
type options struct {
	openaiOpts []openai.Option
}

// WithHTTPClient 设置发送请求使用的 HTTP 客户端。
func WithHTTPClient(hc *http.Client) Option {
	return func(o *options) { o.openaiOpts = append(o.openaiOpts, openai.WithHTTPClient(hc)) }
}

// WithOpenAI 传入嵌入的 openai.Client 的选项，其中 WithImageSizes 对 OpenRouter 的图片接口不起作用。
func WithOpenAI(opts ...openai.Option) Option {
	return func(o *options) { o.openaiOpts = append(o.openaiOpts, opts...) }
}

// New 按 cfg 创建 Client，BaseURL 为空时使用 OpenRouter 的地址。
func New(cfg ai.ModelConfig, opts ...Option) *Client {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &Client{openai.New(cfg, o.openaiOpts...)}
}

var aspectRatios = map[ai.Aspect]string{ai.Square: "1:1", ai.Portrait: "2:3", ai.Landscape: "3:2"}

// imageRef 是请求中引用的一张参考图。
type imageRef struct {
	Type     string `json:"type"`
	ImageURL struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

// imageParams 是生成图片接口的请求体。
type imageParams struct {
	Model           string     `json:"model"`
	Prompt          string     `json:"prompt"`
	AspectRatio     string     `json:"aspect_ratio,omitempty"`
	Quality         string     `json:"quality,omitempty"`
	InputReferences []imageRef `json:"input_references,omitempty"`
}

// imageResponse 是生成图片接口的响应。
type imageResponse struct {
	Data []struct {
		B64JSON   string `json:"b64_json"`
		MediaType string `json:"media_type"`
	} `json:"data"`
}

// Image 实现 ai.Imager。有参考图时按参考图编辑或改绘。
func (c *Client) Image(ctx context.Context, req ai.ImageRequest) (ai.Media, error) {
	if req.Prompt == "" {
		return ai.Media{}, errors.New("ai/openrouter: image prompt is required")
	}
	p := imageParams{Model: c.Model(), Prompt: req.Prompt, Quality: req.Quality}
	if req.Aspect != "" {
		var ok bool
		if p.AspectRatio, ok = aspectRatios[req.Aspect]; !ok {
			return ai.Media{}, errors.Newf("ai/openrouter: unknown aspect %q", req.Aspect)
		}
	}
	for _, ref := range req.References {
		var r imageRef
		r.Type = "image_url"
		r.ImageURL.URL = ref.DataURL()
		p.InputReferences = append(p.InputReferences, r)
	}
	var resp imageResponse
	if err := c.OpenAI().Post(ctx, "images", p, &resp); err != nil {
		return ai.Media{}, errors.Wrap(err, "ai/openrouter: generate image")
	}
	if len(resp.Data) == 0 || resp.Data[0].B64JSON == "" {
		return ai.Media{}, errors.New("ai/openrouter: no image returned")
	}
	data, err := base64.StdEncoding.DecodeString(resp.Data[0].B64JSON)
	if err != nil {
		return ai.Media{}, errors.Wrap(err, "ai/openrouter: decode image")
	}
	mime := resp.Data[0].MediaType
	if mime == "" {
		mime = http.DetectContentType(data)
	}
	return ai.Media{Data: data, MIME: mime}, nil
}

// Decide 实现 ai.Decider，使用 OpenRouter 的 /systemone 接口。
func (c *Client) Decide(ctx context.Context, req ai.DecisionRequest) (ai.Decision, error) {
	return systemone.Wrap(c.Client).Decide(ctx, req)
}
