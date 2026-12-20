package store

import (
	"regexp"
	"strings"
)

type EntityMode string

const (
	EntityModeMerge    EntityMode = "merge"
	EntityModeProvided EntityMode = "provided"
	EntityModeAuto     EntityMode = "auto"
)

func ValidEntityMode(mode EntityMode) bool {
	switch mode {
	case EntityModeMerge, EntityModeProvided, EntityModeAuto:
		return true
	default:
		return false
	}
}

var filePathEntityPattern = regexp.MustCompile(`(?:^|[\s"'(])([.\w/-]+\.\w{1,10})(?:[\s"'),.]|$)`)

var techDictionary = map[string]bool{
	"Go": true, "Rust": true, "Python": true, "Java": true, "Kotlin": true,
	"Swift": true, "Ruby": true, "Elixir": true, "Zig": true, "Lua": true,
	"Dart": true, "Scala": true, "Perl": true, "Haskell": true, "OCaml": true,
	"Julia": true, "Clojure": true,
	"JavaScript": true, "TypeScript": true, "React": true, "Vue": true,
	"Angular": true, "Svelte": true, "Next": true, "Nuxt": true,
	"Node": true, "Deno": true, "Bun": true, "Vite": true, "Webpack": true,
	"SQLite": true, "PostgreSQL": true, "Postgres": true, "MySQL": true,
	"Redis": true, "MongoDB": true, "DynamoDB": true, "Cassandra": true,
	"Qdrant": true, "Milvus": true, "Chroma": true, "Pinecone": true,
	"Neo4j": true, "Weaviate": true, "Elasticsearch": true,
	"Docker": true, "Kubernetes": true, "Terraform": true, "Ansible": true,
	"Nginx": true, "Caddy": true, "Kafka": true, "RabbitMQ": true,
	"AWS": true, "GCP": true, "Azure": true, "Vercel": true, "Netlify": true,
	"Cloudflare": true, "Supabase": true, "Firebase": true,
	"Ollama": true, "OpenAI": true, "Claude": true, "Anthropic": true,
	"PyTorch": true, "TensorFlow": true, "LangChain": true, "LlamaIndex": true,
	"FAISS": true, "Hugging": true,
	"Git": true, "GitHub": true, "GitLab": true, "Cobra": true,
	"FastAPI": true, "Flask": true, "Django": true, "Rails": true,
	"Spring": true, "Express": true, "Gin": true, "Echo": true, "Fiber": true,
	"Pytest": true, "Jest": true, "Vitest": true,
	"gRPC": true, "GraphQL": true, "WebSocket": true, "OAuth": true,
	"JWT": true, "YAML": true, "TOML": true, "Protobuf": true,
	"MAGMA": true, "MCP": true, "RLM": true,
}

var acronymStopwords = map[string]bool{
	"IN": true, "ON": true, "AT": true, "TO": true, "BY": true,
	"OR": true, "AN": true, "IF": true, "IS": true, "IT": true,
	"OF": true, "AS": true, "DO": true, "NO": true, "SO": true,
	"UP": true, "WE": true, "HE": true, "MY": true, "BE": true,
	"GO":  true,
	"THE": true, "AND": true, "FOR": true, "ARE": true, "BUT": true,
	"NOT": true, "YOU": true, "ALL": true, "CAN": true, "HER": true,
	"WAS": true, "ONE": true, "OUR": true, "OUT": true, "HAS": true,
	"HAD": true, "HOW": true, "MAN": true, "NEW": true, "NOW": true,
	"OLD": true, "SEE": true, "WAY": true, "MAY": true, "SAY": true,
	"SHE": true, "TWO": true, "USE": true, "BOY": true, "DID": true,
	"GET": true, "HIM": true, "HIS": true, "LET": true, "PUT": true,
	"TOP": true, "TOO": true, "ANY": true,
}

func isRegexWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isPathBodyByte(b byte) bool {
	return isRegexWordByte(b) || b == '.' || b == '/' || b == '-'
}

func isCamelCaseWord(tok string) bool {
	if len(tok) < 4 || tok[0] < 'A' || tok[0] > 'Z' || tok[1] < 'a' || tok[1] > 'z' {
		return false
	}
	segs := 1
	i := 2
	for i < len(tok) {
		c := tok[i]
		if c >= 'a' && c <= 'z' {
			i++
			continue
		}
		if c >= 'A' && c <= 'Z' {
			if i+1 >= len(tok) || tok[i+1] < 'a' || tok[i+1] > 'z' {
				return false
			}
			segs++
			i += 2
			continue
		}
		return false
	}
	return segs >= 2
}

func isAllCaps2To6(tok string) bool {
	if len(tok) < 2 || len(tok) > 6 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < 'A' || tok[i] > 'Z' {
			return false
		}
	}
	return true
}

func isWideCapToken(tok string) bool {
	if len(tok) < 2 || tok[0] < 'A' || tok[0] > 'Z' {
		return false
	}
	for i := 1; i < len(tok); i++ {
		c := tok[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func isURLStopByte(b byte) bool {
	switch b {
	case '\t', '\n', '\f', '\r', ' ', '"', '\'', '<', '>', ')':
		return true
	default:
		return false
	}
}

func ExtractEntities(text string) []string {
	return extractEntitiesCore(text, nil)
}

func ExtractEntitiesIndexed(text string, knownEntities map[string]bool) []string {
	return extractEntitiesCore(text, knownEntities)
}

func extractEntitiesCore(text string, knownEntities map[string]bool) []string {
	n := len(text)
	if n == 0 {
		return nil
	}
	hasKnown := len(knownEntities) > 0

	var camelStack [8]string
	camels := camelStack[:0]
	var capsStack [8]string
	caps := capsStack[:0]
	var dictStack [8]string
	dicts := dictStack[:0]
	var wideStack [8]string
	wides := wideStack[:0]
	var knownWordStack [8]string
	knownWords := knownWordStack[:0]

	hasDotWord := false
	hasHTTP := false
	hasAtWord := false
	hasCJKQuote := false

	i := 0
	for i < n {
		b := text[i]
		if isRegexWordByte(b) {
			if b == 'h' && !hasHTTP && i+8 <= n {
				if strings.HasPrefix(text[i:], "http://") && !isURLStopByte(text[i+7]) {
					hasHTTP = true
				} else if i+9 <= n && strings.HasPrefix(text[i:], "https://") && !isURLStopByte(text[i+8]) {
					hasHTTP = true
				}
			}
			wStart := i
			hasUnderscore := b == '_'
			i++
			for i < n && isRegexWordByte(text[i]) {
				if text[i] == '_' {
					hasUnderscore = true
				}
				if text[i] == 'h' && !hasHTTP && i+8 <= n {
					if strings.HasPrefix(text[i:], "http://") && !isURLStopByte(text[i+7]) {
						hasHTTP = true
					} else if i+9 <= n && strings.HasPrefix(text[i:], "https://") && !isURLStopByte(text[i+8]) {
						hasHTTP = true
					}
				}
				i++
			}
			tok := text[wStart:i]
			if !hasUnderscore {
				if isCamelCaseWord(tok) {
					camels = append(camels, tok)
				} else if isAllCaps2To6(tok) && !acronymStopwords[tok] {
					caps = append(caps, tok)
				}
				if techDictionary[tok] {
					dicts = append(dicts, tok)
				}
				if hasKnown {
					if isWideCapToken(tok) && !acronymStopwords[tok] && knownEntities[tok] {
						wides = append(wides, tok)
					}
					if !acronymStopwords[tok] && knownEntities[tok] {
						knownWords = append(knownWords, tok)
					}
				}
			} else {
				subStart := wStart
				for k := wStart; k <= i; k++ {
					if k == i || text[k] == '_' {
						if k > subStart {
							sub := text[subStart:k]
							if techDictionary[sub] {
								dicts = append(dicts, sub)
							}
							if hasKnown && !acronymStopwords[sub] && knownEntities[sub] {
								knownWords = append(knownWords, sub)
							}
						}
						subStart = k + 1
					}
				}
			}
			continue
		}

		switch b {
		case '.':
			if !hasDotWord && i > 0 && isPathBodyByte(text[i-1]) && i+1 < n && isRegexWordByte(text[i+1]) {
				hasDotWord = true
			}
		case '@':
			if !hasAtWord && i+2 < n {
				c1 := text[i+1]
				if ((c1 >= 'a' && c1 <= 'z') || (c1 >= 'A' && c1 <= 'Z') || c1 == '_') && isRegexWordByte(text[i+2]) {
					hasAtWord = true
				}
			}
		case 0xE3:
			if !hasCJKQuote && i+2 < n && text[i+1] == 0x80 && (text[i+2] == 0x8A || text[i+2] == 0x8C) {
				hasCJKQuote = true
			}
		}
		i++
	}

	totalCand := len(camels) + len(caps) + len(dicts) + len(wides) + len(knownWords)
	if totalCand == 0 && !hasDotWord && !hasHTTP && !hasAtWord && !hasCJKQuote {
		return nil
	}

	seen := make(map[string]bool, totalCand+4)
	entities := make([]string, 0, totalCand+4)
	addEntity := func(e string) {
		if e == "" || seen[e] || acronymStopwords[e] {
			return
		}
		seen[e] = true
		entities = append(entities, e)
	}

	for _, e := range camels {
		addEntity(e)
	}
	for _, e := range caps {
		addEntity(e)
	}
	if hasDotWord {
		for _, m := range filePathEntityPattern.FindAllStringSubmatch(text, -1) {
			addEntity(m[len(m)-1])
		}
	}
	if hasHTTP {
		scanURLEntities(text, addEntity)
	}
	if hasAtWord {
		scanMentionEntities(text, addEntity)
	}
	if hasCJKQuote {
		scanCJKQuoteEntities(text, addEntity)
	}
	for _, word := range dicts {
		if !seen[word] {
			seen[word] = true
			entities = append(entities, word)
		}
	}
	if hasKnown {
		for _, cand := range wides {
			addEntity(cand)
		}
		for _, word := range knownWords {
			addEntity(word)
		}
	}
	if len(entities) == 0 {
		return nil
	}
	return entities
}

func scanURLEntities(text string, add func(string)) {
	n := len(text)
	i := 0
	for i < n {
		idx := strings.Index(text[i:], "http")
		if idx < 0 {
			return
		}
		start := i + idx
		bodyStart := -1
		if start+7 < n && strings.HasPrefix(text[start:], "http://") && !isURLStopByte(text[start+7]) {
			bodyStart = start + 7
		} else if start+8 < n && strings.HasPrefix(text[start:], "https://") && !isURLStopByte(text[start+8]) {
			bodyStart = start + 8
		}
		if bodyStart < 0 {
			i = start + 4
			continue
		}
		end := bodyStart + 1
		for end < n && !isURLStopByte(text[end]) {
			end++
		}
		add(text[start:end])
		i = end
	}
}

func scanMentionEntities(text string, add func(string)) {
	n := len(text)
	i := 0
	for i < n {
		idx := strings.IndexByte(text[i:], '@')
		if idx < 0 {
			return
		}
		at := i + idx
		if at+2 < n {
			c1 := text[at+1]
			if ((c1 >= 'a' && c1 <= 'z') || (c1 >= 'A' && c1 <= 'Z') || c1 == '_') && isRegexWordByte(text[at+2]) {
				end := at + 3
				for end < n && isRegexWordByte(text[end]) {
					end++
				}
				add(text[at+1 : end])
				i = end
				continue
			}
		}
		i = at + 1
	}
}

func scanCJKQuoteEntities(text string, add func(string)) {
	n := len(text)
	i := 0
	for i+5 < n {
		if text[i] == 0xE3 && text[i+1] == 0x80 && (text[i+2] == 0x8A || text[i+2] == 0x8C) {
			contentStart := i + 3
			closePos := -1
			for j := contentStart; j+2 < n; j++ {
				if text[j] == 0xE3 && text[j+1] == 0x80 && (text[j+2] == 0x8B || text[j+2] == 0x8D) {
					closePos = j
					break
				}
			}
			if closePos < 0 {
				return
			}
			if closePos > contentStart {
				add(text[contentStart:closePos])
			}
			i = closePos + 3
			continue
		}
		i++
	}
}

func ResolveEntities(content string, provided []string, mode EntityMode) []string {
	return ResolveEntitiesIndexed(content, provided, mode, nil)
}

func ResolveEntitiesIndexed(content string, provided []string, mode EntityMode, knownEntities map[string]bool) []string {
	switch mode {
	case EntityModeProvided:
		return MergeEntities(provided, nil)
	case EntityModeAuto:
		return MergeEntities(nil, ExtractEntitiesIndexed(content, knownEntities))
	default:
		return MergeEntities(provided, ExtractEntitiesIndexed(content, knownEntities))
	}
}

func SplitWords(text string) []string {
	out := make([]string, 0, min(64, len(text)/5+1))
	n := len(text)
	i := 0
	for i < n {
		b := text[i]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
			start := i
			i++
			for i < n {
				c := text[i]
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
					i++
				} else {
					break
				}
			}
			out = append(out, text[start:i])
			continue
		}
		i++
	}
	return out
}

func MergeEntities(provided, extracted []string) []string {
	capHint := len(provided) + len(extracted)
	if capHint == 0 {
		return []string{}
	}
	seen := make(map[string]bool, capHint)
	merged := make([]string, 0, capHint)
	for _, e := range provided {
		if e != "" && !seen[e] {
			seen[e] = true
			merged = append(merged, e)
		}
	}
	for _, e := range extracted {
		if e != "" && !seen[e] {
			seen[e] = true
			merged = append(merged, e)
		}
	}
	return merged
}
