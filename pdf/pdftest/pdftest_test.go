package pdftest_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-tenon/tenon/v2/document/convert"
	convertpdf "github.com/go-tenon/tenon/v2/document/convert/pdf"
	"github.com/go-tenon/tenon/v2/pdf"
	"github.com/go-tenon/tenon/v2/pdf/pdftest"
)

func html(s string) []byte { return []byte(s) }

func TestRenderer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := pdftest.New()
	_, ok := r.Last()
	assert.False(t, ok)

	data, err := r.Render(ctx, pdf.Document{HTML: html("<h1>发票 1</h1>")})
	require.NoError(t, err)
	assert.Equal(t, pdftest.Blank, data)
	data[0] = 'x'
	assert.Equal(t, byte('%'), pdftest.Blank[0], "Render must return a copy")

	_, err = r.Render(ctx, pdf.Document{HTML: html("<h1>发票 2</h1>")})
	require.NoError(t, err)
	assert.Equal(t, []string{"<h1>发票 1</h1>", "<h1>发票 2</h1>"}, r.Rendered())
	last, ok := r.Last()
	assert.True(t, ok)
	assert.Equal(t, "<h1>发票 2</h1>", last)

	boom := errors.New("boom")
	r.FailWith(boom)
	_, err = r.Render(ctx, pdf.Document{HTML: html("x")})
	assert.ErrorIs(t, err, boom)
	assert.Len(t, r.Rendered(), 2)

	r.Reset()
	assert.Empty(t, r.Rendered())
	_, err = r.Render(ctx, pdf.Document{HTML: html("x")})
	assert.NoError(t, err)

	_, err = r.Render(ctx, pdf.Document{})
	assert.Error(t, err)
}

func TestBlankIsValidPDF(t *testing.T) {
	t.Parallel()
	c := convertpdf.New(convertpdf.Options{})
	t.Cleanup(func() { c.Close() })
	doc, err := c.Convert(context.Background(), convert.Input{Reader: bytes.NewReader(pdftest.Blank)})
	require.NoError(t, err)
	assert.Len(t, doc.Sections, 1)
}
