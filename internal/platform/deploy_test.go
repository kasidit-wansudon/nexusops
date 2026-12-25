package platform

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kasidit-wansudon/nexusops/internal/pkg/config"
	projectconfig "github.com/kasidit-wansudon/nexusops/internal/project/config"
)

func TestProviderOfTheServerIsTheDefault(t *testing.T) {
	s := &Service{cfg: &config.AppConfig{Provider: "kubernetes"}}
	for file, want := range map[string]string{
		"name: shop\nversion: '1'":                                 "kubernetes",
		"name: shop\nversion: '1'\ndeploy: {provider: docker}":     "docker",
		"name: shop\nversion: '1'\ndeploy: {provider: kubernetes}": "kubernetes",
	} {
		cfg, err := projectconfig.Parse([]byte(file))
		require.NoError(t, err)
		assert.Equal(t, want, s.completeSpec(SpecFromConfig(cfg.Deploy), Spec{}).Provider)
	}
}
