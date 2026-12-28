package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf16"
	"unsafe"

	"github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
	"github.com/mnemon-dev/mnemon/internal/horizon/view"
	sqlite "modernc.org/sqlite"
)

var (
	benchDriverOnce sync.Once
	globalSQLCount  atomic.Int64
)

type countingSQLDriver struct {
	inner driver.Driver
}

func (d *countingSQLDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingSQLConn{inner: c}, nil
}

type countingSQLConn struct {
	inner driver.Conn
}

func (c *countingSQLConn) Prepare(query string) (driver.Stmt, error) {
	st, err := c.inner.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &countingSQLStmt{inner: st}, nil
}

func (c *countingSQLConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.inner.(driver.ConnPrepareContext); ok {
		st, err := pc.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		return &countingSQLStmt{inner: st}, nil
	}
	return c.Prepare(query)
}

func (c *countingSQLConn) Close() error {
	return c.inner.Close()
}

func (c *countingSQLConn) Begin() (driver.Tx, error) {
	return c.inner.Begin()
}

func (c *countingSQLConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.inner.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.inner.Begin()
}

func (c *countingSQLConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.inner.(driver.ExecerContext); ok {
		res, err := ec.ExecContext(ctx, query, args)
		if err != driver.ErrSkip {
			globalSQLCount.Add(1)
		}
		return res, err
	}
	return nil, driver.ErrSkip
}

func (c *countingSQLConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if qc, ok := c.inner.(driver.QueryerContext); ok {
		rows, err := qc.QueryContext(ctx, query, args)
		if err != driver.ErrSkip {
			globalSQLCount.Add(1)
		}
		return rows, err
	}
	return nil, driver.ErrSkip
}

func (c *countingSQLConn) CheckNamedValue(nv *driver.NamedValue) error {
	if nvc, ok := c.inner.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

type countingSQLStmt struct {
	inner driver.Stmt
}

func (s *countingSQLStmt) Close() error {
	return s.inner.Close()
}

func (s *countingSQLStmt) NumInput() int {
	return s.inner.NumInput()
}

func (s *countingSQLStmt) Exec(args []driver.Value) (driver.Result, error) {
	globalSQLCount.Add(1)
	return s.inner.Exec(args)
}

func (s *countingSQLStmt) Query(args []driver.Value) (driver.Rows, error) {
	globalSQLCount.Add(1)
	return s.inner.Query(args)
}

func (s *countingSQLStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	globalSQLCount.Add(1)
	if sec, ok := s.inner.(driver.StmtExecContext); ok {
		return sec.ExecContext(ctx, args)
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return s.inner.Exec(vals)
}

func (s *countingSQLStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	globalSQLCount.Add(1)
	if sqc, ok := s.inner.(driver.StmtQueryContext); ok {
		return sqc.QueryContext(ctx, args)
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return s.inner.Query(vals)
}

func ensureCountingDriver() {
	benchDriverOnce.Do(func() {
		sql.Register("sqlite_horizon_bench", &countingSQLDriver{inner: &sqlite.Driver{}})
	})
}

func setUnexportedDBField(target any, fieldName string, db *sql.DB) {
	rv := reflect.ValueOf(target).Elem()
	rf := rv.FieldByName(fieldName)
	ptr := (**sql.DB)(unsafe.Pointer(rf.UnsafeAddr()))
	old := *ptr
	*ptr = db
	if old != nil {
		_ = old.Close()
	}
}

func openCountingUnifiedStore(tb testing.TB) (*store.Store, string) {
	tb.Helper()
	ensureCountingDriver()
	dir := tb.TempDir()
	st, err := store.OpenUnified(dir, false)
	if err != nil {
		tb.Fatal(err)
	}
	dbPath := filepath.Join(dir, store.HorizonDBName)
	wq := url.Values{}
	wq.Add("_pragma", "busy_timeout(5000)")
	wq.Add("_pragma", "synchronous(NORMAL)")
	wq.Add("_pragma", "foreign_keys(ON)")
	wq.Set("_txlock", "immediate")
	wdb, err := sql.Open("sqlite_horizon_bench", store.SQLiteURI(dbPath, wq))
	if err != nil {
		_ = st.Close()
		tb.Fatal(err)
	}
	wdb.SetMaxOpenConns(1)
	if err := wdb.Ping(); err != nil {
		_ = wdb.Close()
		_ = st.Close()
		tb.Fatal(err)
	}

	rq := url.Values{}
	rq.Set("_pragma", "busy_timeout(5000)")
	rq.Add("_pragma", "foreign_keys(ON)")
	rq.Add("_pragma", "query_only(ON)")
	rq.Add("_pragma", "cache_size(-1000)")
	rq.Set("mode", "ro")
	rdb, err := sql.Open("sqlite_horizon_bench", store.SQLiteURI(dbPath, rq))
	if err != nil {
		_ = wdb.Close()
		_ = st.Close()
		tb.Fatal(err)
	}
	rdb.SetMaxOpenConns(4)
	rdb.SetMaxIdleConns(2)
	if err := rdb.Ping(); err != nil {
		_ = rdb.Close()
		_ = wdb.Close()
		_ = st.Close()
		tb.Fatal(err)
	}

	setUnexportedDBField(st, "db", wdb)
	setUnexportedDBField(st, "unifiedReaders", rdb)
	tb.Cleanup(func() { _ = st.Close() })
	return st, dir
}

func makeScaleTexts(count int) []string {
	docs := make([]string, count)
	for i := 0; i < count; i++ {
		switch i % 5 {
		case 0:
			docs[i] = fmt.Sprintf(
				"HttpServer deployment batch-%04d local_cache auth-token read:scope enabled SQLite and PostgreSQL with gRPC canarytoken check at ./internal/horizon/store/hz_views.go by @horizon_team https://mnemon.dev/spec/%d 《分布式记忆架构》 灰度发布比例 10%% 确认 ⺀𰀀 İskender",
				i, i,
			)
		case 1:
			docs[i] = fmt.Sprintf(
				"Session turn %04d: 核心存储引擎完成二级缓存收敛与索引扫描，批次延迟保持稳定，流水线验证正常通过，系统吞吐量满足预期基线要求。",
				i,
			)
		case 2:
			docs[i] = fmt.Sprintf(
				"Architecture note %04d discussing Athena and OptMem memory consolidation over immutable timeline snapshots without regex overhead or quadratic loops.",
				i,
			)
		case 3:
			docs[i] = fmt.Sprintf(
				"Incident review %04d: primary cluster experienced write amplification during timeline projection; resolved by batching SQLite statements and reusing maps.",
				i,
			)
		default:
			docs[i] = fmt.Sprintf(
				"研发周报 %04d：完成 TypeScript 前端渲染与 Go 后端检索链路联调，确认回滚预案与监控告警阈值设置完毕。",
				i,
			)
		}
	}
	return docs
}

func makeBatchPutUpserts(batchIdx int, recordCount int, ws string) []store.Upsert {
	now := "2026-12-05T10:00:00Z"
	day := "2026-12-05"
	upserts := make([]store.Upsert, 0, recordCount*2)
	for i := 0; i < recordCount; i++ {
		docID := fmt.Sprintf("b%04d-doc-%04d", batchIdx, i)
		chunkID := fmt.Sprintf("%s-00000", docID)
		content := fmt.Sprintf(
			"user: Batch %d record %d discussing Athena HttpServer SQLite canarytoken 灰度发布二级缓存 optimization\n{\"trace\":\"meta-%d\",\"step\":%d}\nRef [rec:123e4567-e89b-12d3-a456-426614174000] settled.",
			batchIdx, i, batchIdx, i,
		)
		docVal := store.RecordValue{
			ID:          docID,
			Kind:        "memory-document",
			Title:       "Original document",
			Content:     content,
			Scope:       "project",
			WorkspaceID: &ws,
			Date:        &day,
			State:       "archived",
			Signals:     1,
			Version:     1,
			CreatedAt:   now,
			UpdatedAt:   now,
			History:     []any{},
			Data: map[string]any{
				"source":   fmt.Sprintf("session://codex/s-%02d#m%04d", i%8, i),
				"sourceId": "src-main",
				"role":     "user",
				"eventAt":  now,
			},
		}
		upserts = append(upserts, store.EncodeRecord(docVal, ""))

		links := []any{}
		if i > 0 {
			links = append(links, map[string]any{
				"id":      fmt.Sprintf("b%04d-doc-%04d-00000", batchIdx, i-1),
				"version": 1,
				"type":    "causal",
				"weight":  0.85,
			})
		}
		if i >= 2 {
			links = append(links, map[string]any{
				"id":      fmt.Sprintf("b%04d-doc-%04d-00000", batchIdx, i-2),
				"version": 1,
				"type":    "entity",
				"weight":  0.75,
			})
		}
		chunkData := map[string]any{
			"source":     fmt.Sprintf("session://codex/s-%02d#m%04d", i%8, i),
			"sourceId":   "src-main",
			"session":    fmt.Sprintf("sess-%02d", i%8),
			"role":       "user",
			"eventAt":    now,
			"documentID": docID,
			"start":      0,
			"end":        len(content),
			"entities":   []string{"Athena"},
			"links":      links,
		}
		if i%10 == 9 {
			chunkData["mnemonSupersedes"] = map[string]any{
				"id":      fmt.Sprintf("b%04d-doc-%04d-00000", batchIdx, i-1),
				"version": 1,
			}
		}
		chunkVal := store.RecordValue{
			ID:          chunkID,
			Kind:        "memory-record",
			Title:       "Original record",
			Content:     content,
			Scope:       "project",
			WorkspaceID: &ws,
			Date:        &day,
			State:       "active",
			Signals:     1,
			Version:     1,
			CreatedAt:   now,
			UpdatedAt:   now,
			History:     []any{},
			Data:        chunkData,
		}
		upserts = append(upserts, store.EncodeRecord(chunkVal, content))
	}
	return upserts
}

func makeTimelineState(itemCount int, chunkIDs []string, iter int) store.TimelineState {
	st := store.EmptyTimelineState()
	st.Watermark = int64(itemCount + iter + 1)
	if st.Memory.Facts == nil {
		st.Memory.Facts = make(map[string][]store.FactValue, itemCount)
	}
	if st.SourceProcessed == nil {
		st.SourceProcessed = make(map[string]store.SourceProgress, len(chunkIDs))
	}
	threadCount := max(2, itemCount/5)
	st.Memory.Threads = make([]store.Thread, threadCount)
	for i := 0; i < threadCount; i++ {
		st.Memory.Threads[i] = store.Thread{
			ID:    fmt.Sprintf("t%d", i),
			Title: fmt.Sprintf("灰度上线与性能优化主线 %d", i),
		}
	}
	pickRec := func(idx int) string {
		return chunkIDs[idx%len(chunkIDs)]
	}
	st.Memory.Events = make([]store.Event, itemCount)
	for i := 0; i < itemCount; i++ {
		st.Memory.Events[i] = store.Event{
			Thread:   fmt.Sprintf("t%d", i%threadCount),
			Date:     fmt.Sprintf("2026/12/%02d", (i%28)+1),
			Text:     fmt.Sprintf("确认批次 %d-%d 灰度比例与二级缓存延迟达标", iter, i),
			Entities: []string{"Athena", "SQLite"},
			Records:  []string{pickRec(i), pickRec(i + 1)},
		}
	}
	st.Memory.FactOrder = make([]string, itemCount)
	for i := 0; i < itemCount; i++ {
		key := fmt.Sprintf("灰度配置项_%04d", i)
		st.Memory.FactOrder[i] = key
		st.Memory.Facts[key] = []store.FactValue{
			{
				Value:    "5%（已作废）",
				Date:     "2026/12/01",
				Entities: []string{"Athena"},
				Records:  []string{pickRec(i)},
			},
			{
				Value:    fmt.Sprintf("%d%%", 10+(iter%20)),
				Date:     "2026/12/05",
				Entities: []string{"Athena"},
				Records:  []string{pickRec(i), pickRec(i + 2)},
			},
		}
	}
	dirCount := max(2, itemCount/5)
	st.Memory.Directives = make([]store.Directive, dirCount)
	for i := 0; i < dirCount; i++ {
		st.Memory.Directives[i] = store.Directive{
			Thread:  fmt.Sprintf("t%d", i%threadCount),
			Date:    "2026/12/05",
			Text:    fmt.Sprintf("发布规则 %d：灰度扩容前必须核验回滚开关与告警指标", i),
			Records: []string{pickRec(i), pickRec(i + 3)},
		}
	}
	for _, cid := range chunkIDs {
		st.SourceProcessed[cid] = store.SourceProgress{Version: 1}
	}
	return st
}

type benchStubPlanner struct{}

func (benchStubPlanner) Complete(_ context.Context, _ string, _ string) (string, safety.Usage, error) {
	return "NOTE: check Athena canarytoken rollout\nAthena canarytoken\nSQLite 灰度发布\n二级缓存 HttpServer", safety.Usage{}, nil
}

func (p benchStubPlanner) CompleteWith(ctx context.Context, system, prompt string, _ int) (string, safety.Usage, error) {
	return p.Complete(ctx, system, prompt)
}

type benchStubJudge struct{}

func (benchStubJudge) Decide(_ context.Context, _ any, questions map[string]llm.Question) (map[string]float64, safety.Usage, error) {
	out := make(map[string]float64, len(questions))
	for k := range questions {
		if len(k) > 0 && k[0] == 's' {
			out[k] = 0.05
		} else {
			out[k] = 0.92
		}
	}
	return out, safety.Usage{}, nil
}

func TestScaleHorizonBenchZeroCommentsAndSanity(t *testing.T) {
	fset := token.NewFileSet()
	touched := []string{
		"bm25.go",
		"lexical.go",
		"retrieval_tokens.go",
		"retrieval_entities.go",
		"hz_views.go",
		"store.go",
		"digest.go",
		"records_write.go",
		"query.go",
		"index_build.go",
		"index_relations.go",
		"recall.go",
		"neighbors.go",
		"read.go",
		"scale_horizon_bench_test.go",
		filepath.Join("..", "retrieve", "judge.go"),
		filepath.Join("..", "retrieve", "pool.go"),
		filepath.Join("..", "view", "search.go"),
	}
	for _, path := range touched {
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if len(f.Comments) > 0 {
			pos := fset.Position(f.Comments[0].Pos())
			t.Fatalf("zero-comment violation in %s:%d (found %d comment groups)", path, pos.Line, len(f.Comments))
		}
	}

	refLatin := regexp.MustCompile(`[a-z0-9]+(?:[-_:][a-z0-9]+)*`)
	refHan := regexp.MustCompile(`\p{Han}+`)
	refLexicalTokens := func(text string) []string {
		out := refLatin.FindAllString(strings.ToLower(strings.ReplaceAll(text, "\u0130", "i\u0307")), -1)
		if out == nil {
			out = []string{}
		}
		for _, run := range refHan.FindAllString(text, -1) {
			units := utf16.Encode([]rune(run))
			if len(units) == 1 {
				out = append(out, run)
			}
			for i := 0; i+1 < len(units); i++ {
				pair := units[i : i+2]
				if utf16.IsSurrogate(rune(pair[0])) != utf16.IsSurrogate(rune(pair[1])) || utf16.IsSurrogate(rune(pair[0])) && (pair[0] >= 0xdc00 || pair[1] < 0xdc00) {
					out = append(out, fmt.Sprintf("\x00%04x%04x", pair[0], pair[1]))
				} else {
					out = append(out, string(utf16.Decode(pair)))
				}
			}
		}
		return out
	}
	refIndic := regexp.MustCompile(`[\x{0900}-\x{097F}]+|[\x{0980}-\x{09FF}]+`)
	refStoreTokens := func(text string) []string {
		out := refLatin.FindAllString(strings.ToLower(strings.ReplaceAll(text, "İ", "i\u0307")), -1)
		if out == nil {
			out = []string{}
		}
		runes := []rune(text)
		for start := 0; start < len(runes); {
			if !unicode.Is(unicode.Han, runes[start]) {
				start++
				continue
			}
			end := start + 1
			for end < len(runes) && unicode.Is(unicode.Han, runes[end]) {
				end++
			}
			if end-start == 1 {
				out = append(out, string(runes[start]))
			}
			for i := start; i+1 < end; i++ {
				out = append(out, string(runes[i:i+2]))
			}
			start = end
		}
		for _, run := range refIndic.FindAllString(text, -1) {
			for _, word := range strings.FieldsFunc(run, func(r rune) bool {
				return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
			}) {
				if word = strings.TrimLeftFunc(word, unicode.IsMark); word != "" {
					out = append(out, word)
				}
			}
		}
		return out
	}

	samples := append(makeScaleTexts(25),
		"বাংলা ভাষা। काली बिल्ली 玄鲸 cedar",
		"",
		"İstanbul İskender WİTH foo-İbar İ-bar Kelvin AK-47",
		"汉字 猫 ⺀𰀀 𰀀𰀁 auth-token_v2:read",
		"École русский カタカナ 한국어 --- ___ ::: a-b_c:d-",
		"HttpServer HTTPServer FastAPI gRPC SQL IN THE ./cmd/root.go a.go b.go /etc/config.yml https://a.co/x?y=1) @alice_1 @a 《书名》 「引用《内嵌》」",
	)
	refEntPats := []*regexp.Regexp{
		regexp.MustCompile(`\b([A-Z][a-z]+(?:[A-Z][a-z]+)+)\b`),
		regexp.MustCompile(`\b([A-Z]{2,6})\b`),
		regexp.MustCompile(`(?:^|[\s"'(])([.\w/-]+\.\w{1,10})(?:[\s"'),.]|$)`),
		regexp.MustCompile(`https?://[^\s"'<>)]+`),
		regexp.MustCompile(`@([a-zA-Z_]\w+)`),
		regexp.MustCompile(`[《「]([^》」]+)[》」]`),
	}
	refWidePat := regexp.MustCompile(`\b([A-Z][a-zA-Z0-9]+)\b`)
	refAcronymStop := map[string]bool{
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
	refTechDict := map[string]bool{
		"Go": true, "Rust": true, "Python": true, "Java": true, "Kotlin": true,
		"Swift": true, "Ruby": true, "Elixir": true, "Zig": true, "Lua": true,
		"Dart": true, "Scala": true, "Perl": true, "Haskell": true, "OCaml": true,
		"Julia": true, "Clojure": true, "JavaScript": true, "TypeScript": true,
		"React": true, "Vue": true, "Angular": true, "Svelte": true, "Next": true,
		"Nuxt": true, "Node": true, "Deno": true, "Bun": true, "Vite": true,
		"Webpack": true, "SQLite": true, "PostgreSQL": true, "Postgres": true,
		"MySQL": true, "Redis": true, "MongoDB": true, "DynamoDB": true,
		"Cassandra": true, "Qdrant": true, "Milvus": true, "Chroma": true,
		"Pinecone": true, "Neo4j": true, "Weaviate": true, "Elasticsearch": true,
		"Docker": true, "Kubernetes": true, "Terraform": true, "Ansible": true,
		"Nginx": true, "Caddy": true, "Kafka": true, "RabbitMQ": true,
		"AWS": true, "GCP": true, "Azure": true, "Vercel": true, "Netlify": true,
		"Cloudflare": true, "Supabase": true, "Firebase": true, "Ollama": true,
		"OpenAI": true, "Claude": true, "Anthropic": true, "PyTorch": true,
		"TensorFlow": true, "LangChain": true, "LlamaIndex": true, "FAISS": true,
		"Hugging": true, "Git": true, "GitHub": true, "GitLab": true, "Cobra": true,
		"FastAPI": true, "Flask": true, "Django": true, "Rails": true,
		"Spring": true, "Express": true, "Gin": true, "Echo": true, "Fiber": true,
		"Pytest": true, "Jest": true, "Vitest": true, "gRPC": true, "GraphQL": true,
		"WebSocket": true, "OAuth": true, "JWT": true, "YAML": true, "TOML": true,
		"Protobuf": true, "MAGMA": true, "MCP": true, "RLM": true,
	}
	refExtractIndexed := func(text string, known map[string]bool) []string {
		seen := map[string]bool{}
		var entities []string
		for _, pat := range refEntPats {
			for _, m := range pat.FindAllStringSubmatch(text, -1) {
				e := m[len(m)-1]
				if e == "" || seen[e] || refAcronymStop[e] {
					continue
				}
				seen[e] = true
				entities = append(entities, e)
			}
		}
		splitW := strings.FieldsFunc(text, func(r rune) bool {
			return !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9')
		})
		for _, w := range splitW {
			if refTechDict[w] && !seen[w] {
				seen[w] = true
				entities = append(entities, w)
			}
		}
		if len(known) > 0 {
			for _, m := range refWidePat.FindAllStringSubmatch(text, -1) {
				c := m[len(m)-1]
				if c != "" && !seen[c] && !refAcronymStop[c] && known[c] {
					seen[c] = true
					entities = append(entities, c)
				}
			}
			for _, w := range splitW {
				if w != "" && !seen[w] && !refAcronymStop[w] && known[w] {
					seen[w] = true
					entities = append(entities, w)
				}
			}
		}
		return entities
	}

	knownSample := map[string]bool{"Athena": true, "OptMem": true, "canarytoken": true, "FastAPI": true}
	for _, s := range samples {
		if got, want := store.LexicalTokens(s), refLexicalTokens(s); !reflect.DeepEqual(got, want) {
			t.Fatalf("LexicalTokens(%q) mismatch:\n got=%q\nwant=%q", s, got, want)
		}
		if got, want := store.Tokens(s), refStoreTokens(s); !reflect.DeepEqual(got, want) {
			t.Fatalf("Tokens(%q) mismatch:\n got=%q\nwant=%q", s, got, want)
		}
		if got, want := store.ExtractEntities(s), refExtractIndexed(s, nil); !reflect.DeepEqual(got, want) {
			t.Fatalf("ExtractEntities(%q) mismatch:\n got=%q\nwant=%q", s, got, want)
		}
		if got, want := store.ExtractEntitiesIndexed(s, knownSample), refExtractIndexed(s, knownSample); !reflect.DeepEqual(got, want) {
			t.Fatalf("ExtractEntitiesIndexed(%q) mismatch:\n got=%q\nwant=%q", s, got, want)
		}
	}

	for cp := rune(0); cp <= unicode.MaxRune; cp += 17 {
		if utf16.IsSurrogate(cp) {
			continue
		}
		probe := "a-" + string(cp) + ":z"
		if got, want := store.Tokens(probe), refStoreTokens(probe); !reflect.DeepEqual(got, want) {
			t.Fatalf("Tokens probe U+%04X mismatch: got=%q want=%q", cp, got, want)
		}
	}

	ctx := context.Background()
	st, dir := openCountingUnifiedStore(t)
	ws := "/bench/workspace"
	upserts := makeBatchPutUpserts(0, 10, ws)
	beforeSQL := globalSQLCount.Load()
	rev, err := st.Put(ctx, store.PutRequest{Upsert: upserts})
	if err != nil || rev == "" {
		t.Fatalf("Put failed: rev=%q err=%v", rev, err)
	}
	putSQL := globalSQLCount.Load() - beforeSQL
	if putSQL <= 0 {
		t.Fatalf("expected positive SQL query count, got %d", putSQL)
	}

	ov, err := store.OpenOverlayForStore(st, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer ov.Close()
	chunkIDs := make([]string, 10)
	for i := range chunkIDs {
		chunkIDs[i] = fmt.Sprintf("b0000-doc-%04d-00000", i)
	}
	tl := makeTimelineState(10, chunkIDs, 0)
	if _, err := ov.SaveTimelines(ctx, store.Scope{WorkspaceID: &ws}, "", tl); err != nil {
		t.Fatalf("SaveTimelines failed: %v", err)
	}
	ev, err := store.LoadEvidence(ctx, st, rev, store.Scope{WorkspaceID: &ws}, chunkIDs)
	if err != nil || len(ev) != 10 {
		t.Fatalf("LoadEvidence got %d err=%v", len(ev), err)
	}
}

func BenchmarkScaleLexicalBM25(b *testing.B) {
	queries := []string{
		"Athena SQLite 灰度发布",
		"auth-token local_cache read:scope",
		"二级缓存 吞吐量",
		"HttpServer canarytoken",
		"İskender ⺀𰀀",
	}
	for _, n := range []int{1, 10, 100} {
		count := 10 * n
		docs := makeScaleTexts(count)
		b.Run(fmt.Sprintf("LexicalTokensAndBM25/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				idx := store.NewBM25(docs)
				for _, q := range queries {
					top := idx.Top(q, 20)
					if len(top) == 0 {
						b.Fatal("expected hits")
					}
				}
			}
		})
		b.Run(fmt.Sprintf("StoreTokensAndTokenize/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				total := 0
				for _, doc := range docs {
					total += len(store.Tokens(doc))
					total += len(store.Tokenize(doc))
				}
				if total == 0 {
					b.Fatal("expected tokens")
				}
			}
		})
	}
}

func BenchmarkScaleEntityExtraction(b *testing.B) {
	known := map[string]bool{
		"Athena":      true,
		"Mnemon":      true,
		"canarytoken": true,
		"Horizon":     true,
	}
	for _, n := range []int{1, 10, 100} {
		count := 10 * n
		docs := makeScaleTexts(count)
		b.Run(fmt.Sprintf("ExtractEntities/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				total := 0
				for _, doc := range docs {
					total += len(store.ExtractEntities(doc))
				}
				if total == 0 {
					b.Fatal("expected entities")
				}
			}
		})
		b.Run(fmt.Sprintf("ExtractEntitiesIndexed/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				total := 0
				for _, doc := range docs {
					total += len(store.ExtractEntitiesIndexed(doc, known))
				}
				if total == 0 {
					b.Fatal("expected indexed entities")
				}
			}
		})
	}
}

func BenchmarkScaleHzTimelineProjection(b *testing.B) {
	ctx := context.Background()
	ws := "/bench/workspace"
	scope := store.Scope{WorkspaceID: &ws}

	for _, n := range []int{1, 10, 100} {
		count := 10 * n
		b.Run(fmt.Sprintf("SaveTimelinesProjectHz/n=%d", n), func(b *testing.B) {
			st, dir := openCountingUnifiedStore(b)
			upserts := makeBatchPutUpserts(0, count, ws)
			if _, err := st.Put(ctx, store.PutRequest{Upsert: upserts}); err != nil {
				b.Fatal(err)
			}
			ov, err := store.OpenOverlayForStore(st, dir, false)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = ov.Close() })

			chunkIDs := make([]string, count)
			for i := range chunkIDs {
				chunkIDs[i] = fmt.Sprintf("b0000-doc-%04d-00000", i)
			}
			state0 := makeTimelineState(count, chunkIDs, 0)
			tok, err := ov.SaveTimelines(ctx, scope, "", state0)
			if err != nil {
				b.Fatal(err)
			}
			state1 := makeTimelineState(count, chunkIDs, 1)
			state2 := makeTimelineState(count, chunkIDs, 2)

			b.ReportAllocs()
			startSQL := globalSQLCount.Load()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				nextState := state1
				if i%2 == 1 {
					nextState = state2
				}
				var sErr error
				tok, sErr = ov.SaveTimelines(ctx, scope, tok, nextState)
				if sErr != nil {
					b.Fatal(sErr)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(globalSQLCount.Load()-startSQL)/float64(b.N), "sql/op")
		})

		b.Run(fmt.Sprintf("ViewBuildAndRead/n=%d", n), func(b *testing.B) {
			st, dir := openCountingUnifiedStore(b)
			upserts := makeBatchPutUpserts(0, count, ws)
			rev, err := st.Put(ctx, store.PutRequest{Upsert: upserts})
			if err != nil {
				b.Fatal(err)
			}
			ov, err := store.OpenOverlayForStore(st, dir, false)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = ov.Close() })
			chunkIDs := make([]string, count)
			for i := range chunkIDs {
				chunkIDs[i] = fmt.Sprintf("b0000-doc-%04d-00000", i)
			}
			if _, err := ov.SaveTimelines(ctx, scope, "", makeTimelineState(min(count, 50), chunkIDs, 0)); err != nil {
				b.Fatal(err)
			}
			vs, err := view.OpenViews(st, dir, false)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = vs.Close() })

			itemCount := min(count, 200)
			items := make([]view.ViewSearchItem, itemCount)
			sources := make(map[string][]store.Reference, itemCount)
			for i := 0; i < itemCount; i++ {
				id := chunkIDs[i]
				items[i] = view.ViewSearchItem{
					ID:        id,
					Content:   fmt.Sprintf("Synthesized finding %d grounded on Athena rollout", i),
					Score:     0.95,
					CreatedAt: "2026-12-05T10:00:00Z",
				}
				sources[id] = []store.Reference{{ID: id}}
			}
			spec := view.ViewSpec{
				ID:            "bench-view",
				Task:          "Summarize Athena rollout status",
				Scope:         scope,
				MaxItems:      min(50, max(12, itemCount)),
				MaxCharacters: 48000,
			}
			rv, err := vs.BuildSearch(ctx, view.RegisterViewRequest{ViewSpec: spec}, true, func(context.Context, view.ViewSpec) (view.ViewSearchSnapshot, error) {
				return view.ViewSearchSnapshot{
					DeliveryPolicyVersion: view.CurrentDeliveryPolicyVersion,
					Items:                 items,
					Sources:               sources,
					RawRevision:           rev,
				}, nil
			})
			if err != nil {
				b.Fatal(err)
			}
			expectedRev := rv.Revision

			b.ReportAllocs()
			startSQL := globalSQLCount.Load()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				updated, bErr := vs.BuildSearch(ctx, view.RegisterViewRequest{
					ViewSpec:         spec,
					ExpectedRevision: expectedRev,
				}, false, func(context.Context, view.ViewSpec) (view.ViewSearchSnapshot, error) {
					srcCopy := make(map[string][]store.Reference, len(sources))
					for k, v := range sources {
						srcCopy[k] = append([]store.Reference(nil), v...)
					}
					return view.ViewSearchSnapshot{
						DeliveryPolicyVersion: view.CurrentDeliveryPolicyVersion,
						Items:                 items,
						Sources:               srcCopy,
						RawRevision:           rev,
					}, nil
				})
				if bErr != nil {
					b.Fatal(bErr)
				}
				expectedRev = updated.Revision
				page, rErr := vs.Read(ctx, view.ReadViewRequest{ID: "bench-view", Scope: scope})
				if rErr != nil || (len(page.SearchItems) == 0 && page.Text == "") {
					b.Fatalf("Read failed: searchItems=%d err=%v", len(page.SearchItems), rErr)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(globalSQLCount.Load()-startSQL)/float64(b.N), "sql/op")
		})
	}
}

func BenchmarkScaleIngestAndRecall(b *testing.B) {
	ctx := context.Background()
	ws := "/bench/workspace"
	scope := store.Scope{WorkspaceID: &ws}

	for _, n := range []int{1, 10, 100} {
		count := 10 * n

		b.Run(fmt.Sprintf("BatchPutRecords/n=%d", n), func(b *testing.B) {
			st, _ := openCountingUnifiedStore(b)
			b.ReportAllocs()
			var totalSQL int64
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				upserts := makeBatchPutUpserts(i+1, count, ws)
				before := globalSQLCount.Load()
				b.StartTimer()
				if _, err := st.Put(ctx, store.PutRequest{Upsert: upserts}); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				totalSQL += globalSQLCount.Load() - before
				b.StartTimer()
			}
			b.StopTimer()
			b.ReportMetric(float64(totalSQL)/float64(b.N), "sql/op")
		})

		b.Run(fmt.Sprintf("LoadEvidence/n=%d", n), func(b *testing.B) {
			st, _ := openCountingUnifiedStore(b)
			upserts := makeBatchPutUpserts(0, count, ws)
			rev, err := st.Put(ctx, store.PutRequest{Upsert: upserts})
			if err != nil {
				b.Fatal(err)
			}
			evCount := min(200, count)
			ids := make([]string, evCount)
			for i := 0; i < evCount; i++ {
				ids[i] = fmt.Sprintf("b0000-doc-%04d-00000", i)
			}
			b.ReportAllocs()
			startSQL := globalSQLCount.Load()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, lErr := store.LoadEvidence(ctx, st, rev, scope, ids)
				if lErr != nil || len(got) != evCount {
					b.Fatalf("LoadEvidence got=%d want=%d err=%v", len(got), evCount, lErr)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(globalSQLCount.Load()-startSQL)/float64(b.N), "sql/op")
		})

		b.Run(fmt.Sprintf("DerivedIndexColdBuild/n=%d", n), func(b *testing.B) {
			st, _ := openCountingUnifiedStore(b)
			upserts := makeBatchPutUpserts(0, count, ws)
			rev, err := st.Put(ctx, store.PutRequest{Upsert: upserts})
			if err != nil {
				b.Fatal(err)
			}
			policy := &store.IndexPolicy{
				Version:    1,
				Lexical:    true,
				Entities:   true,
				Relations:  true,
				Temporal:   true,
				Supersedes: true,
				Recency:    true,
				Traversal:  true,
			}
			b.ReportAllocs()
			startSQL := globalSQLCount.Load()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, qErr := st.Query(ctx, store.QueryRequest{
					Revision:       rev,
					Scope:          scope,
					Index:          policy,
					CandidateLimit: 50,
					Input: map[string]json.RawMessage{
						"query": json.RawMessage(`"Why did Athena HttpServer SQLite canarytoken change"`),
						"match": json.RawMessage(`"words"`),
					},
				})
				if qErr != nil || len(res.IDs) == 0 {
					b.Fatalf("cold Query err=%v ids=%d", qErr, len(res.IDs))
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(globalSQLCount.Load()-startSQL)/float64(b.N), "sql/op")
		})

		b.Run(fmt.Sprintf("IndexedRecallAndNeighbors/n=%d", n), func(b *testing.B) {
			st, _ := openCountingUnifiedStore(b)
			upserts := makeBatchPutUpserts(0, count, ws)
			rev, err := st.Put(ctx, store.PutRequest{Upsert: upserts})
			if err != nil {
				b.Fatal(err)
			}
			stopRuntime, err := st.StartRuntime(ctx)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(stopRuntime)
			if err := st.CatchUpLexical(ctx); err != nil {
				b.Fatal(err)
			}

			policy := &store.IndexPolicy{
				Version:    1,
				Lexical:    true,
				Entities:   true,
				Relations:  true,
				Temporal:   true,
				Supersedes: true,
				Recency:    true,
				Traversal:  true,
			}
			queries := []string{
				"Why did Athena HttpServer SQLite canarytoken change",
				"When was 灰度发布二级缓存 settled",
				"Athena SQLite batch",
			}
			neighborSeedIDs := []string{
				"b0000-doc-0000-00000",
				fmt.Sprintf("b0000-doc-%04d-00000", count/2),
			}
			_, _ = st.Query(ctx, store.QueryRequest{
				Revision: rev,
				Scope:    scope,
				Index:    policy,
				Input: map[string]json.RawMessage{
					"query": json.RawMessage(`"Athena SQLite"`),
					"match": json.RawMessage(`"bm25"`),
				},
			})

			b.ReportAllocs()
			startSQL := globalSQLCount.Load()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				qText, _ := json.Marshal(queries[i%len(queries)])
				res, qErr := st.Query(ctx, store.QueryRequest{
					Revision:       rev,
					Scope:          scope,
					Index:          policy,
					CandidateLimit: 50,
					Input: map[string]json.RawMessage{
						"query": qText,
						"match": json.RawMessage(`"bm25"`),
					},
				})
				if qErr != nil || len(res.IDs) == 0 {
					b.Fatalf("Query err=%v ids=%d", qErr, len(res.IDs))
				}
				adj, aErr := st.Adjacent(ctx, rev, scope, neighborSeedIDs, 3)
				if aErr != nil || len(adj) == 0 {
					b.Fatalf("Adjacent err=%v len=%d", aErr, len(adj))
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(globalSQLCount.Load()-startSQL)/float64(b.N), "sql/op")
		})

		b.Run(fmt.Sprintf("RetrievePoolAndJudge/n=%d", n), func(b *testing.B) {
			st, dir := openCountingUnifiedStore(b)
			baseTime := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
			for i := 0; i < count; i++ {
				txt := fmt.Sprintf(
					"Journal entry %04d discussing Athena HttpServer SQLite canarytoken 灰度发布二级缓存.\n  {\"internalMeta\": %d, \"noise\": true}  \nTicket [task:123e4567-e89b-12d3-a456-426614174000] and 987fcdeb-51a2-43d1-9c45-123456789abc verified.\nFollow-up check passed.",
					i, i,
				)
				if _, wErr := store.Write(ctx, st, store.WriteRequest{
					ID:          fmt.Sprintf("jdoc-%04d", i),
					Text:        txt,
					Scope:       "project",
					WorkspaceID: ws,
					At:          baseTime.Add(time.Duration(i) * time.Minute).Format(time.RFC3339Nano),
				}); wErr != nil {
					b.Fatal(wErr)
				}
			}

			agent, err := retrieve.OpenWithModels(st, dir, retrieve.Config{
				Version:       1,
				Strategy:      retrieve.StrategySimple,
				Consolidation: &consolidate.Config{Mode: consolidate.ModeLayered, BatchCharacters: 2000, MaxBatches: 2},
				View: &retrieve.ViewConfig{
					MaxItems:      16,
					MaxCharacters: 16000,
					MaxCandidates: min(1000, max(48, count)),
				},
			}, false, llm.Models{
				Planner: benchStubPlanner{},
				Judge:   benchStubJudge{},
			})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = agent.Close() })

			b.ReportAllocs()
			startSQL := globalSQLCount.Load()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				v, rErr := agent.Read(ctx, retrieve.ReadRequest{
					Question: "What is the Athena canarytoken and SQLite rollout status?",
					Scope:    scope,
				})
				if rErr != nil || len(v.Records) == 0 {
					b.Fatalf("Read failed: records=%d err=%v", len(v.Records), rErr)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(globalSQLCount.Load()-startSQL)/float64(b.N), "sql/op")
		})
	}
}
