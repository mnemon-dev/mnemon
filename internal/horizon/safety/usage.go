package safety

// Usage records token and currency metering for model calls, shared as a pure
// value type across horizon layers without importing any LLM client logic.
type Usage struct {
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	USD          float64 `json:"usd,omitempty"`
	CNY          float64 `json:"cny,omitempty"`
	// CacheHitTokens are the input tokens served from provider context cache.
	CacheHitTokens int `json:"cacheHitTokens,omitempty"`
	// Cached counts the calls the model cache answered (Config.ModelCache).
	Cached int `json:"cached,omitempty"`
}

// Add accumulates other into u.
func (u *Usage) Add(other Usage) {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.USD += other.USD
	u.CNY += other.CNY
	u.CacheHitTokens += other.CacheHitTokens
	u.Cached += other.Cached
}
