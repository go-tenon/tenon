package settings_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/settings"
)

func TestDiff(t *testing.T) {
	t.Parallel()
	type gateway struct {
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key" settings:"secret"`
	}
	type cfg struct {
		Name    string   `json:"name"`
		Gateway gateway  `json:"gateway"`
		Models  []string `json:"models"`
	}
	db := open(t)
	keys := crypt.New(crypt.Config{Key: crypt.GenerateKey()})
	group := settings.New(db, "llm", cfg{}, settings.WithCrypt(keys))

	old := cfg{
		Name:    "a",
		Gateway: gateway{BaseURL: "https://gw.example", APIKey: "sk-1"},
		Models:  []string{"m1"},
	}
	assert.Empty(t, group.Diff(old, old))

	next := old
	next.Gateway.APIKey = "sk-2"
	next.Models = []string{"m1", "m2"}
	assert.Equal(t, []string{"gateway.api_key", "models"}, group.Diff(old, next))
}
