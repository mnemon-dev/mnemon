package workspace

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"strings"

	hzconsolidate "github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
)

const (
	EnvHorizonDataRoot       = "MNEMON_HORIZON_DATA_ROOT"
	EnvHorizonConfig         = "MNEMON_HORIZON_CONFIG"
	EnvHorizonModel          = "MNEMON_HORIZON_MODEL"
	EnvHorizonLocalBaseURL   = "MNEMON_HORIZON_LOCAL_BASE_URL"
)

// DefaultDataRoot resolves the conventional local data root when --data-root is omitted.
func DefaultDataRoot() (string, error) {
	if raw := strings.TrimSpace(os.Getenv(EnvHorizonDataRoot)); raw != "" {
		return filepath.Abs(raw)
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("cannot resolve home directory for default Horizon data root; set --data-root or $MNEMON_HORIZON_DATA_ROOT")
	}
	return filepath.Join(home, ".local", "share", "mnemon-horizon"), nil
}

// DefaultMemoryConfigPath returns the conventional user config path (~/.config/mnemon-horizon/memory-config.json).
func DefaultMemoryConfigPath() (string, error) {
	if raw := strings.TrimSpace(os.Getenv(EnvHorizonConfig)); raw != "" {
		return filepath.Abs(raw)
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("cannot resolve home directory for default memory-config.json")
	}
	return filepath.Join(home, ".config", "mnemon-horizon", "memory-config.json"), nil
}

// DefaultMemoryConfig returns the built-in strategy skeleton so callers do not
// need to hand-write internal retrieval/consolidation boilerplate.
func DefaultMemoryConfig() hzretrieve.Config {
	return hzretrieve.Config{
		Version:  1,
		Strategy: hzretrieve.StrategySimple,
		View: &hzretrieve.ViewConfig{
			MaxItems:        20,
			MaxCharacters:   12000,
			MaxCandidates:   48,
			Compact:         true,
			RouteBeforePack: true,
			SearchMode:      hzretrieve.SearchModeGrounded,
			Order:           "time",
		},
		Consolidation: &hzconsolidate.Config{
			Mode:           "layered",
			LinkCandidates: 8,
		},
		Index: &hzstore.IndexPolicy{
			Version:    1,
			Entities:   true,
			Relations:  true,
			Supersedes: true,
		},
	}
}

func hasPaidModel(cfg hzretrieve.Config) bool {
	check := func(m *hzllm.ModelConfig) bool {
		return m != nil && m.Kind != "" && m.Kind != "local"
	}
	if check(cfg.Planner) || check(cfg.Judge) || check(cfg.Consolidator) {
		return true
	}
	for _, list := range cfg.Choices {
		for i := range list {
			if check(&list[i]) {
				return true
			}
		}
	}
	return false
}

// EnsureProductIndexDefaults enables entities, relations, and authoritative
// supersedes indexing by default on Horizon v1 product servers when unset.
func EnsureProductIndexDefaults(cfg *hzretrieve.Config) {
	if cfg != nil && cfg.Index == nil {
		cfg.Index = DefaultMemoryConfig().Index
	}
}

// ApplyMemoryConfigDefaults fills omitted skeleton fields (version, strategy,
// view/consolidation defaults, shared judge, and automatic local budget file
// for paid providers) without overriding explicit user choices.
func ApplyMemoryConfigDefaults(cfg hzretrieve.Config, dataRoot string) hzretrieve.Config {
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	if strings.TrimSpace(cfg.Strategy) == "" {
		cfg.Strategy = hzretrieve.StrategySimple
	}
	if cfg.Consolidation == nil {
		cfg.Consolidation = &hzconsolidate.Config{
			Mode:           "layered",
			LinkCandidates: 8,
		}
	}
	if cfg.View == nil {
		def := DefaultMemoryConfig()
		cfg.View = def.View
	}
	if cfg.Index == nil {
		def := DefaultMemoryConfig()
		cfg.Index = def.Index
	}
	if cfg.Planner == nil && cfg.Consolidator != nil {
		cp := *cfg.Consolidator
		cfg.Planner = &cp
	}
	if cfg.Judge == nil && cfg.Planner != nil {
		if strings.TrimSpace(os.Getenv("JEV_API_KEY")) != "" {
			jevModel := cmp.Or(strings.TrimSpace(os.Getenv("JEV_MODEL")), strings.TrimSpace(os.Getenv("MNEMON_JEV_MODEL")), "jev-1.14.0")
			jevBaseURL := strings.TrimSpace(os.Getenv("JEV_BASE_URL"))
			cfg.Judge = &hzllm.ModelConfig{
				Kind:    "jev",
				Model:   jevModel,
				BaseURL: jevBaseURL,
				KeyEnv:  "JEV_API_KEY",
			}
		} else {
			cp := *cfg.Planner
			cfg.Judge = &cp
		}
	}
	if hasPaidModel(cfg) && strings.TrimSpace(cfg.BudgetFile) == "" && strings.TrimSpace(dataRoot) != "" {
		if absRoot, err := filepath.Abs(dataRoot); err == nil {
			cfg.BudgetFile = filepath.Join(absRoot, "model-budget.db")
		}
	}
	return cfg
}

func autoModelConfigFromEnv() *hzllm.ModelConfig {
	if strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) != "" {
		model := cmp.Or(strings.TrimSpace(os.Getenv(EnvHorizonModel)), "gpt-4.1-mini")
		baseURL := cmp.Or(strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")), "https://api.openai.com/v1")
		mc := &hzllm.ModelConfig{
			Kind:    "openai",
			Model:   model,
			BaseURL: baseURL,
			KeyEnv:  "OPENAI_API_KEY",
			API:     "chat",
		}
		if model != "gpt-4.1-mini" && model != "gpt-4o-mini" {
			mc.PriceIn = 0.40
			mc.PriceOut = 1.60
		}
		return mc
	}
	if strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")) != "" {
		return &hzllm.ModelConfig{
			Kind:    "deepseek",
			Model:   cmp.Or(strings.TrimSpace(os.Getenv(EnvHorizonModel)), "deepseek-chat"),
			BaseURL: strings.TrimSpace(os.Getenv("DEEPSEEK_BASE_URL")),
			KeyEnv:  "DEEPSEEK_API_KEY",
		}
	}
	if localURL := strings.TrimSpace(os.Getenv(EnvHorizonLocalBaseURL)); localURL != "" {
		return &hzllm.ModelConfig{
			Kind:    "local",
			Model:   cmp.Or(strings.TrimSpace(os.Getenv(EnvHorizonModel)), "local"),
			BaseURL: localURL,
		}
	}
	return nil
}

// ResolveMemoryConfig resolves a Horizon memory configuration by priority:
//  1. Explicit config path (or $MNEMON_HORIZON_CONFIG) -> must exist and parse;
//  2. Conventional ~/.config/mnemon-horizon/memory-config.json if present on disk;
//  3. Environment variable auto-wire (OPENAI_API_KEY, DEEPSEEK_API_KEY, or MNEMON_HORIZON_LOCAL_BASE_URL);
//  4. Model-free default skeleton when allowModelFree is true (enabling all zero-model operations and BM25 lexical search).
func ResolveMemoryConfig(explicitPath, dataRoot string, allowModelFree bool) (hzretrieve.Config, error) {
	cfgPath := strings.TrimSpace(explicitPath)
	if cfgPath == "" {
		cfgPath = strings.TrimSpace(os.Getenv(EnvHorizonConfig))
	}
	if cfgPath != "" {
		absPath, err := filepath.Abs(cfgPath)
		if err != nil {
			return hzretrieve.Config{}, err
		}
		cfg, err := ReadMemoryConfig(absPath)
		if err != nil {
			return hzretrieve.Config{}, err
		}
		cfg = ApplyMemoryConfigDefaults(cfg, dataRoot)
		if cfg.Planner == nil && cfg.Judge == nil && cfg.Consolidator == nil && allowModelFree {
			cfg.AllowModelFree = true
		}
		return cfg, nil
	}

	if convPath, err := DefaultMemoryConfigPath(); err == nil && convPath != "" {
		if info, statErr := os.Stat(convPath); statErr == nil && !info.IsDir() {
			cfg, rErr := ReadMemoryConfig(convPath)
			if rErr != nil {
				return hzretrieve.Config{}, rErr
			}
			cfg = ApplyMemoryConfigDefaults(cfg, dataRoot)
			if cfg.Planner == nil && cfg.Judge == nil && cfg.Consolidator == nil && allowModelFree {
				cfg.AllowModelFree = true
			}
			return cfg, nil
		}
	}

	if auto := autoModelConfigFromEnv(); auto != nil {
		cfg := DefaultMemoryConfig()
		cfg.Planner = auto
		return ApplyMemoryConfigDefaults(cfg, dataRoot), nil
	}

	if allowModelFree {
		cfg := DefaultMemoryConfig()
		cfg.AllowModelFree = true
		return cfg, nil
	}
	return hzretrieve.Config{}, hzretrieve.ErrNoModelConfigured
}
