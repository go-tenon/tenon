package aitest_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-tenon/tenon/v2/ai"
	"github.com/go-tenon/tenon/v2/ai/aitest"
)

func TestImager(t *testing.T) {
	img := aitest.NewImager()
	got, err := img.Image(t.Context(), ai.ImageRequest{Prompt: "猫", Aspect: ai.Square})
	require.NoError(t, err)
	assert.Equal(t, aitest.PNG, got)
	assert.Equal(t, []ai.ImageRequest{{Prompt: "猫", Aspect: ai.Square}}, img.Requests())

	jpeg := ai.Media{Data: []byte("jpeg"), MIME: "image/jpeg"}
	img = aitest.NewImager(jpeg)
	got, err = img.Image(t.Context(), ai.ImageRequest{Prompt: "a"})
	require.NoError(t, err)
	assert.Equal(t, jpeg, got)
	_, err = img.Image(t.Context(), ai.ImageRequest{Prompt: "b"})
	assert.ErrorContains(t, err, "unexpected image request 2, script has 1 results")

	boom := errors.New("boom")
	img.FailWith(boom)
	_, err = img.Image(t.Context(), ai.ImageRequest{Prompt: "c"})
	assert.ErrorIs(t, err, boom)
	assert.Len(t, img.Requests(), 3)
}

func TestSpeakerAndTranscriber(t *testing.T) {
	sp := aitest.NewSpeaker()
	audio, err := sp.Speak(t.Context(), ai.SpeechRequest{Text: "你好", Voice: "alloy"})
	require.NoError(t, err)
	assert.Equal(t, ai.Media{Data: []byte("你好"), MIME: "audio/mpeg"}, audio)

	// 默认的 Speaker 和 Transcriber 首尾相接，文字原样往返。
	tr := aitest.NewTranscriber()
	text, err := tr.Transcribe(t.Context(), ai.TranscriptionRequest{Audio: audio})
	require.NoError(t, err)
	assert.Equal(t, "你好", text)

	tr = aitest.NewTranscriber("预设")
	text, err = tr.Transcribe(t.Context(), ai.TranscriptionRequest{Audio: audio, Language: "zh"})
	require.NoError(t, err)
	assert.Equal(t, "预设", text)
	assert.Equal(t, "zh", tr.Requests()[0].Language)
}

func TestEmbedder(t *testing.T) {
	e := aitest.NewEmbedder(16)
	req := ai.EmbedRequest{Inputs: []ai.Content{ai.Text("猫"), ai.Text("狗"), ai.Text("猫")}}
	vecs, err := e.Embed(t.Context(), req)
	require.NoError(t, err)
	require.Len(t, vecs, 3)
	assert.Len(t, vecs[0], 16)
	assert.Equal(t, vecs[0], vecs[2])
	assert.Equal(t, aitest.Vector(ai.Text("狗"), 16), vecs[1])
	assert.InDelta(t, 1, dot(vecs[0], vecs[0]), 1e-5)
	assert.Less(t, dot(vecs[0], vecs[1]), float32(0.9))
	assert.Equal(t, []ai.EmbedRequest{req}, e.Requests())

	// 图片按内容计算向量；Same 让描述和图片得到相同的向量。
	cat := ai.Content{ai.MediaPart(ai.Media{Data: []byte("CAT"), MIME: "image/png"})}
	dog := ai.Content{ai.MediaPart(ai.Media{Data: []byte("DOG"), MIME: "image/png"})}
	e.Same(ai.Text("一只猫"), cat)
	vecs, err = e.Embed(t.Context(), ai.EmbedRequest{Inputs: []ai.Content{cat, dog, ai.Text("一只猫")}, Purpose: ai.ForQuery})
	require.NoError(t, err)
	assert.Equal(t, vecs[2], vecs[0])
	assert.Equal(t, aitest.Vector(dog, 16), vecs[1])
	assert.Less(t, dot(vecs[0], vecs[1]), float32(0.9))

	_, err = e.Embed(t.Context(), ai.EmbedRequest{Inputs: []ai.Content{{}}})
	assert.ErrorContains(t, err, "empty content")
}

func dot(a, b []float32) float32 {
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func TestReranker(t *testing.T) {
	docs := []ai.Content{ai.Text("Django 框架"), ai.Text("Rails 是 Ruby 框架"), ai.Text("React 前端库")}
	rr := aitest.NewReranker()
	got, err := rr.Rerank(t.Context(), ai.Text("Ruby 框架"), docs, 2)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, 1, got[0].Index)
	assert.Equal(t, 1.0, got[0].Score)
	assert.Equal(t, ai.Ranked{Index: 0, Score: 2.0 / 6}, got[1]) // “框架”命中查询的 6 个字符中的 2 个
	assert.Equal(t, []aitest.RerankRequest{{Query: ai.Text("Ruby 框架"), Docs: docs, Limit: 2}}, rr.Requests())

	preset := []ai.Ranked{{Index: 2, Score: 0.9}}
	rr = aitest.NewReranker(preset)
	got, err = rr.Rerank(t.Context(), ai.Text("q"), docs, 0)
	require.NoError(t, err)
	assert.Equal(t, preset, got)
}

func TestDecider(t *testing.T) {
	req := ai.DecisionRequest{Input: "x", Questions: []ai.Question{
		ai.YesNo("y", "?"),
		ai.Choice("c", "?", ai.ChoiceOption{Value: "a"}, ai.ChoiceOption{Value: "b"}),
		ai.Score("s", "?", ai.Levels("低", "高")...),
	}}
	d := aitest.NewDecider()
	res, err := d.Decide(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, 0.5, res.Answers["y"].Probability)
	assert.Equal(t, "a", res.Answers["c"].Choice)
	assert.Equal(t, 1.0, res.Answers["c"].ProbabilityOf("a"))
	assert.Equal(t, "低", res.Answers["s"].Label())

	d = aitest.NewDecider(map[string]ai.Answer{"y": {Probability: 0.9}})
	res, err = d.Decide(t.Context(), req)
	require.NoError(t, err)
	assert.True(t, res.Answers["y"].Yes(0.8))
	assert.Equal(t, "a", res.Answers["c"].Choice, "预设中没有的问题用默认值")
	_, err = d.Decide(t.Context(), req)
	assert.ErrorContains(t, err, "unexpected decision request 2")
	assert.Len(t, d.Requests(), 2)

	_, err = d.Decide(t.Context(), ai.DecisionRequest{})
	assert.ErrorContains(t, err, "input is required")
}

// TestCompleter 检查 Completer 替身的默认回复、预设脚本、错误注入和请求记录。
func TestCompleter(t *testing.T) {
	t.Parallel()
	req := ai.CompleteRequest{Messages: []ai.Message{{Role: ai.RoleUser, Content: "hello"}}}

	c := aitest.NewCompleter()
	got, err := c.Complete(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, "hello", got)

	c = aitest.NewCompleter("one", "two")
	got, err = c.Complete(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, "one", got)
	got, err = c.Complete(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, "two", got)
	_, err = c.Complete(t.Context(), req)
	assert.ErrorContains(t, err, "unexpected complete request 3")
	assert.Len(t, c.Requests(), 3)
}
