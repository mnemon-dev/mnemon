package sessioninput

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/protobuf/encoding/protowire"
	_ "modernc.org/sqlite"
)

type readerDB struct {
	s  *scan
	tx *sql.Tx
}

func (s *scan) database() error {
	input, err := openSQLiteInput(s.path)
	if err != nil {
		return err
	}
	defer input.close()
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(input.path)}
	params := url.Values{"mode": {"ro"}, "_pragma": {"query_only(1)", "trusted_schema(0)", "busy_timeout(3000)"}}
	if input.immutable {
		params.Set("immutable", "1")
	}
	uri.RawQuery = params.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(s.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d := readerDB{s, tx}
	if err := d.read(); err != nil {
		return err
	}
	return input.check()
}
func (d readerDB) has(table string) bool {
	var n int
	return d.tx.QueryRowContext(d.s.ctx, "SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?", table).Scan(&n) == nil
}

// All SQL is static. A local database has no authority to supply a query.
// A single read transaction sees messages, session heads and text parts together.
func (d readerDB) rows(query string, fn func([]string) error) error {
	rows, err := d.tx.QueryContext(d.s.ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return err
	}
	cols := make([]sql.NullString, len(names))
	dst := make([]any, len(cols))
	for i := range cols {
		dst[i] = &cols[i]
	}
	for rows.Next() {
		if err := rows.Scan(dst...); err != nil {
			return err
		}
		v := make([]string, len(cols))
		for i, c := range cols {
			if len(c.String) > maxSnapshotBytes {
				return fmt.Errorf("oversize database field")
			}
			v[i] = c.String
		}
		if err := fn(v); err != nil {
			return err
		}
	}
	return rows.Err()
}
func (d readerDB) column(table, name string) bool {
	var n int
	return d.tx.QueryRowContext(d.s.ctx, "SELECT 1 FROM pragma_table_info(?) WHERE name=?", table, name).Scan(&n) == nil
}

type pooledZstdDecoder struct {
	dec *zstd.Decoder
	in  []byte
	out []byte
}

var zstdDecoderPool = sync.Pool{
	New: func() any {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(maxSnapshotBytes), zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil
		}
		return &pooledZstdDecoder{dec: dec}
	},
}

func decodeCompressedBytes(p *pooledZstdDecoder, data []byte) (any, error) {
	raw, err := p.dec.DecodeAll(data, p.out[:0])
	if err != nil {
		if cap(raw) <= 1<<20 {
			p.out = raw[:0]
		}
		return nil, err
	}
	if len(raw) > maxSnapshotBytes {
		return nil, fmt.Errorf("snapshot exceeds %d bytes", maxSnapshotBytes)
	}
	v, derr := decode(raw)
	if cap(raw) <= 1<<20 {
		p.out = raw[:0]
	} else {
		p.out = nil
	}
	return v, derr
}

func compressedJSON(data []byte) (any, error) {
	if pv := zstdDecoderPool.Get(); pv != nil {
		p := pv.(*pooledZstdDecoder)
		v, err := decodeCompressedBytes(p, data)
		zstdDecoderPool.Put(p)
		return v, err
	}
	decoder, err := zstd.NewReader(bytes.NewReader(data), zstd.WithDecoderMaxMemory(maxSnapshotBytes), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	raw, err := bounded(decoder, maxSnapshotBytes)
	if err != nil {
		return nil, err
	}
	return decode(raw)
}

func compressedJSONString(data string) (any, error) {
	if pv := zstdDecoderPool.Get(); pv != nil {
		p := pv.(*pooledZstdDecoder)
		p.in = append(p.in[:0], data...)
		v, err := decodeCompressedBytes(p, p.in)
		if cap(p.in) > 1<<20 {
			p.in = nil
		} else {
			p.in = p.in[:0]
		}
		zstdDecoderPool.Put(p)
		return v, err
	}
	return compressedJSON([]byte(data))
}
func (d readerDB) read() error {
	s := d.s
	switch s.format.ID {
	case "opencode", "kilo", "mimocode", "icodemate", "zcode":
		return d.openCode()
	case "goose", "crush", "augure-desktop", "hermes", "shelley", "omnigent":
		return d.messages()
	case "antigravity", "antigravity-cli":
		if filepath.Base(s.path) == "conversation_summaries.db" {
			if !d.column("conversation_summaries", "parent_conversation_id") {
				return nil
			}
			return d.rows("SELECT conversation_id,parent_conversation_id FROM conversation_summaries WHERE parent_conversation_id IS NOT NULL", func(v []string) error {
				if s.spawnParents == nil {
					s.spawnParents = map[string]string{}
				}
				s.spawnParents[v[0]] = v[1]
				return nil
			})
		}
		return d.antigravity()
	case "cursor-ide":
		return d.cursor()
	case "devin":
		return d.devin()
	case "openclaw", "qclaw":
		blob := "NULL"
		if d.column("transcript_events", "event_zstd") {
			blob = "event_zstd"
		}
		return d.rows("SELECT session_id,event_json,"+blob+" FROM transcript_events ORDER BY session_id,seq", func(v []string) error {
			var x any
			var err error
			if v[1] != "" {
				x, err = decodeString(v[1])
			} else {
				x, err = compressedJSONString(v[2])
			}
			if err != nil {
				return err
			}
			if str(x, "type") == "message" {
				m := object(field(x, "message"))
				emit(s.stream(clawID(s.path, v[0])), object(x), m, str(m, "role"), str(x, "id"), m["content"])
			}
			return nil
		})
	case "windsurf", "trae", "traework":
		key := "workbench.panel.aichat.view.aichat.chatdata"
		if s.format.ID == "trae" || s.format.ID == "traework" {
			key = "memento/icube-ai-agent-storage"
		}
		var data string
		err := d.tx.QueryRowContext(s.ctx, "SELECT value FROM ItemTable WHERE key=?", key).Scan(&data)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		v, err := decodeString(data)
		if err != nil {
			return err
		}
		if s.format.ID == "windsurf" {
			return s.ide(object(v))
		}
		for _, conv := range list(field(v, "list")) {
			t := s.stream(str(conv, "sessionId"))
			for _, entry := range list(field(conv, "messages")) {
				m := object(entry)
				body := m["content"]
				if visible(body) == "" {
					body = field(m, "agentTaskContent.content")
				}
				emit(t, m, m, str(m, "role"), str(m, "id", "turnIndex"), body)
			}
		}
		return nil
	case "piebald":
		return d.piebald()
	case "freebuff-desktop":
		return d.freebuffDesktop()
	case "alma":
		return d.alma()
	case "forge", "kiro", "zed":
		return d.container()
	case "warp":
		return d.rows("SELECT conversation_id,exchange_id,input,start_ts,output_status FROM ai_queries ORDER BY conversation_id,start_ts,id", func(v []string) error {
			x, err := decodeString(v[2])
			if err != nil {
				return err
			}
			t := s.stream(v[0])
			for _, entry := range list(x) {
				if body := str(entry, "Query.text"); body != "" {
					t.say(v[1], "user", body, stamp(v[3]))
				}
			}
			if strings.Trim(v[4], "\"") == "Completed" {
				t.commit()
			}
			return nil
		})
	}
	return fmt.Errorf("unsupported SQLite schema for %s", s.format.ID)
}
func (d readerDB) messages() error {
	id := d.s.format.ID
	var lineage string
	if id == "goose" && d.column("sessions", "parent_session_id") {
		lineage = "SELECT id,parent_session_id FROM sessions WHERE parent_session_id IS NOT NULL"
	}
	if id == "omnigent" && d.column("conversations", "parent_conversation_id") {
		lineage = "SELECT workspace_id||':'||id,workspace_id||':'||parent_conversation_id FROM conversations WHERE parent_conversation_id IS NOT NULL"
	}
	if lineage != "" {
		if err := d.rows(lineage, func(v []string) error { d.s.stream(v[0]).link(v[1], "subagent"); return nil }); err != nil {
			return err
		}
	}
	if id == "hermes" || id == "augure-desktop" {
		finish, calls := "NULL", "NULL"
		if d.column("messages", "finish_reason") {
			finish = "finish_reason"
		}
		if d.column("messages", "tool_calls") {
			calls = "tool_calls"
		}
		return d.rows("SELECT session_id,id,role,timestamp,content,"+finish+","+calls+" FROM messages ORDER BY session_id,timestamp,id", func(v []string) error {
			role := roleOf(v[2])
			if role == "" {
				return nil
			}
			body := v[4]
			if strings.HasPrefix(strings.TrimSpace(body), "[") {
				if parsed, err := decodeString(body); err == nil {
					parts := list(parsed)
					if len(parts) > 0 && str(parts[0], "type") != "" {
						body = visible(parts)
					}
				}
			}
			final := (v[5] == "" || v[5] == "stop" || v[5] == "end_turn") && (v[6] == "" || v[6] == "null" || v[6] == "[]")
			d.s.stream(v[0]).public(v[1], role, body, stamp(v[3]), final)
			return nil
		})
	}
	queries := map[string]string{
		"goose":    "SELECT session_id,id,role,created_timestamp,content_json FROM messages WHERE CASE WHEN json_valid(metadata_json) THEN coalesce(json_extract(metadata_json,'$.userVisible'),1) ELSE (metadata_json IS NULL OR metadata_json='') END ORDER BY session_id,created_timestamp,id",
		"crush":    "SELECT session_id,id,role,created_at,parts FROM messages WHERE coalesce(is_summary_message,0)=0 ORDER BY session_id,created_at,id",
		"shelley":  "SELECT conversation_id,message_id,type,created_at,llm_data FROM messages WHERE coalesce(excluded_from_context,0)=0 ORDER BY conversation_id,sequence_id",
		"omnigent": "SELECT workspace_id||':'||conversation_id,id,'',NULL,data FROM conversation_items WHERE type=1 AND status=1 ORDER BY workspace_id,conversation_id,position",
	}
	return d.rows(queries[id], func(v []string) error {
		role := roleOf(v[2])
		if role == "" && id != "omnigent" {
			return nil
		}
		x, err := decodeString(v[4])
		if err != nil {
			return err
		}
		body := ""
		switch id {
		case "crush":
			var a []string
			for _, p := range list(x) {
				if str(p, "type") == "text" {
					a = append(a, str(p, "data.text"))
				}
			}
			body = strings.Join(a, "\n")
		case "shelley":
			var a []string
			for _, p := range list(field(x, "Content")) {
				if str(p, "Type") == "2" {
					a = append(a, str(p, "Text"))
				}
			}
			body = strings.Join(a, "\n")
		case "omnigent":
			role = roleOf(str(x, "role"))
			body = visible(field(x, "content"))
		default:
			body = visible(x)
		}
		d.s.stream(v[0]).public(v[1], role, body, stamp(v[3]), true)
		return nil
	})
}
func (d readerDB) openCode() error {
	if d.column("session", "id") {
		if err := d.rows("SELECT id FROM session", func(v []string) error { d.s.stream(v[0]).identified = true; return nil }); err != nil {
			return err
		}
	}
	if d.has("session_message") {
		return d.rows("SELECT session_id,id,type,time_created,data FROM session_message ORDER BY session_id,seq", func(v []string) error {
			x, err := decodeString(v[4])
			if err != nil {
				return err
			}
			m := object(x)
			if v[2] == "assistant" && field(m, "time.completed") == nil {
				return nil
			}
			d.s.stream(v[0]).public(v[1], roleOf(v[2]), visible(val(m, "content", "text")), stamp(v[3]), str(m, "finish") != "tool-calls")
			return nil
		})
	}
	return d.rows(`SELECT m.session_id,m.id,json_extract(m.data,'$.role'),m.time_created,group_concat(json_extract(p.data,'$.text'),char(10) ORDER BY p.time_created,p.id)
 FROM message m JOIN part p ON p.message_id=m.id AND p.session_id=m.session_id WHERE json_extract(p.data,'$.type')='text' AND coalesce(json_extract(p.data,'$.synthetic'),0)=0 AND coalesce(json_extract(p.data,'$.ignored'),0)=0 GROUP BY m.session_id,m.id ORDER BY m.session_id,m.time_created,m.id`, func(v []string) error {
		d.s.stream(v[0]).public(v[1], roleOf(v[2]), v[4], stamp(v[3]), true)
		return nil
	})
}
func (d readerDB) container() error {
	id := d.s.format.ID
	q := map[string]string{"kiro": "SELECT conversation_id,value,'json' FROM conversations_v2 ORDER BY conversation_id", "zed": "SELECT id,data,data_type FROM threads ORDER BY id", "forge": "SELECT conversation_id,context,'json' FROM conversations ORDER BY conversation_id"}[id]
	return d.rows(q, func(v []string) error {
		var x any
		var err error
		if v[2] == "zstd" {
			x, err = compressedJSONString(v[1])
		} else {
			x, err = decodeString(v[1])
		}
		if err != nil {
			return err
		}
		t := d.s.stream(v[0])
		for _, e := range list(val(x, "messages", "history")) {
			switch id {
			case "forge":
				m := object(field(e, "message.text"))
				emit(t, m, m, str(m, "role"), str(m, "id"), val(m, "raw_content.Text", "content"))
			case "kiro":
				t.say("", "user", str(e, "user.content.Prompt.prompt"), stamp(field(e, "user.timestamp")))
				t.public(str(e, "assistant.Response.message_id"), "assistant", str(e, "assistant.Response.content"), stamp(field(e, "request_metadata.stream_end_timestamp_ms")), true)
			case "zed":
				for _, role := range []string{"User", "Agent"} {
					var a []string
					for _, p := range list(field(e, role+".content")) {
						if s := str(p, "Text"); s != "" {
							a = append(a, s)
						}
					}
					t.public(str(e, role+".id"), roleOf(role), strings.Join(a, "\n"), "", true)
				}
			}
		}
		return nil
	})
}
func (d readerDB) cursor() error {
	return d.rows("SELECT key,value FROM cursorDiskKV WHERE key LIKE 'composerData:%' ORDER BY key", func(v []string) error {
		x, err := decodeString(v[1])
		if err != nil {
			return err
		}
		sid := strings.TrimPrefix(v[0], "composerData:")
		t := d.s.stream(sid)
		emitBubble := func(o any, id string) {
			role := map[string]string{"1": "user", "2": "assistant"}[str(o, "type")]
			t.public(id, role, str(o, "text"), eventTime(o), field(o, "toolFormerData") == nil)
		}
		for _, b := range list(field(x, "conversation")) {
			emitBubble(b, str(b, "bubbleId"))
		}
		for _, h := range list(field(x, "fullConversationHeadersOnly")) {
			id := str(h, "bubbleId")
			var raw []byte
			err := d.tx.QueryRowContext(d.s.ctx, "SELECT value FROM cursorDiskKV WHERE key=?", "bubbleId:"+sid+":"+id).Scan(&raw)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			obj, err := decode(raw)
			if err != nil {
				return err
			}
			emitBubble(obj, id)
		}
		return nil
	})
}
func (d readerDB) devin() error {
	// Edits and retries create a forest. Only a reachable main-chain node
	// belongs to the current conversation when the database identifies a head.
	query := "SELECT m.session_id,m.node_id,m.chat_message,m.created_at,1 FROM message_nodes m ORDER BY m.session_id,m.created_at,m.row_id"
	if d.column("sessions", "main_chain_id") {
		query = `WITH RECURSIVE active(sid,node) AS (
			SELECT id,main_chain_id FROM sessions WHERE main_chain_id IS NOT NULL
			UNION SELECT a.sid,m.parent_node_id FROM active a JOIN message_nodes m ON m.session_id=a.sid AND m.node_id=a.node WHERE m.parent_node_id IS NOT NULL
		) SELECT m.session_id,m.node_id,m.chat_message,m.created_at,(s.main_chain_id IS NULL OR a.node IS NOT NULL)
		  FROM message_nodes m JOIN sessions s ON s.id=m.session_id LEFT JOIN active a ON a.sid=m.session_id AND a.node=m.node_id ORDER BY m.session_id,m.created_at,m.row_id`
	}
	return d.rows(query, func(v []string) error {
		x, err := decodeString(v[2])
		if err != nil {
			return err
		}
		m := object(x)
		if safeBase(v[0]) && d.s.root != "" {
			// The CLI export materializes the selected conversation. Across an
			// import of its parent directory, prefer it to alternate DB nodes.
			file := filepath.Join(filepath.Dir(d.s.path), "transcripts", v[0]+".json")
			if rel, err := filepath.Rel(d.s.root, file); err == nil && filepath.IsLocal(rel) {
				if stat, err := os.Lstat(file); err == nil && stat.Mode().IsRegular() {
					return nil
				}
			}
		}
		t := d.s.stream(v[0])
		role := roleOf(str(m, "role", "source"))
		if v[4] == "0" {
			t.retract(message{id: v[1], role: role})
			return nil
		}
		if eventTime(m) == "" {
			m["timestamp"] = v[3]
		}
		emit(t, m, m, role, v[1], val(m, "content", "message"))
		return nil
	})
}
func protoBytes(b []byte, route ...protowire.Number) []byte {
	for _, wanted := range route {
		var hit []byte
		for len(b) > 0 {
			num, typ, n := protowire.ConsumeTag(b)
			if n < 0 {
				return nil
			}
			b = b[n:]
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return nil
			}
			if num == wanted && typ == protowire.BytesType {
				hit, _ = protowire.ConsumeBytes(b)
				break
			}
			b = b[m:]
		}
		b = hit
	}
	return b
}
func readable(b []byte) bool {
	return len(b) > 0 && utf8.Valid(b) && !slices.ContainsFunc(b, func(c byte) bool { return c < 32 && c != '\n' && c != '\r' && c != '\t' })
}

// PlannerResponse.tool_calls can be pruned from compacted steps. A
// subsequent generic step still carries the call and the same turn ID.
// Match the structured fields without reading tool output.
func antigravityToolStep(payload, metadata, next []byte) bool {
	if len(protoBytes(payload, 20, 7)) != 0 {
		return true
	}
	if len(next) == 0 {
		return false
	}
	if len(metadata) == 0 {
		metadata = protoBytes(payload, 5)
	}
	turn := protoBytes(metadata, 12)
	return len(turn) > 0 && bytes.Equal(turn, protoBytes(next, 12)) && len(protoBytes(next, 4, 1)) > 0 && len(protoBytes(next, 4, 2)) > 0
}

func (d readerDB) antigravity() error {
	sid := strings.TrimSuffix(filepath.Base(d.s.path), filepath.Ext(d.s.path))
	// Brain transcripts expose the displayed conversation and stable step IDs.
	// Directory traversal visits brain before conversations. A directly selected
	// database still stands on its own.
	t := d.s.stream(sid)
	t.identified = true
	t.decoded = true
	if len(t.messages) > 0 {
		return nil
	}
	query := "SELECT idx,step_type,step_payload,NULL,NULL FROM steps WHERE step_type IN (14,15) ORDER BY idx"
	if d.column("steps", "metadata") {
		query = `SELECT s.idx,s.step_type,s.step_payload,s.metadata,n.metadata
 FROM steps s LEFT JOIN steps n ON s.step_type=15 AND n.idx=s.idx+1 AND n.step_type=132
 WHERE s.step_type IN (14,15) ORDER BY s.idx`
	}
	return d.rows(query, func(v []string) error {
		b := []byte(v[2])
		role := ""
		var text []byte
		switch v[1] {
		case "14":
			role = "user"
			text = protoBytes(b, 19, 3, 1)
		case "15":
			role = "assistant"
			text = protoBytes(b, 20, 1)
		default:
			return nil
		}
		// Early trajectories stored a single plain public field. Structured
		// reasoning, tools and metadata are deliberately not walked for strings.
		if len(text) == 0 {
			text = protoBytes(b, 17)
		}
		if readable(text) {
			metadata := []byte(v[3])
			phase := unmarkedReply
			if role == "assistant" && antigravityToolStep(b, metadata, []byte(v[4])) {
				phase = intermediateReply
			}
			t.sayPhase(v[0], role, userRequest(string(text)), antigravityCreatedAt(metadata, b), phase)
			if role == "assistant" && !t.explicit {
				t.commit()
			}
		}
		return nil
	})
}

// Piebald's inactive sibling starts a distinct fork. The enabled sibling
// owns the continued chat; filtering disabled messages before walking the DAG
// would attribute the fork's enabled replies to the original chat.
func (d readerDB) piebald() error {
	var chat string
	var graph []branchNode
	var rows [][]string
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		plan, branched, err := branches(chat, graph, false)
		if err != nil {
			return err
		}
		if !branched {
			for i := range rows {
				plan = append(plan, assignment{i, chat, ""})
			}
		}
		for _, a := range plan {
			v := rows[a.idx]
			t := d.s.stream(a.owner)
			t.identified = true
			t.link(a.parent, "fork")
			if v[5] == "completed" && (graph[a.idx].enabled || a.owner != chat) {
				t.public(v[1], roleOf(v[4]), v[7], stamp(v[6]), true)
			}
		}
		return nil
	}
	err := d.rows(`SELECT m.parent_chat_id,m.id,m.parent_message_id,m.enabled,m.role,m.status,m.created_at,
 (SELECT group_concat(n.content,char(10) ORDER BY p.part_index,c.node_index)
 FROM message_parts p JOIN message_part_text t ON t.message_part_id=p.id JOIN message_content_nodes c ON c.parent_text_part_id=p.id JOIN message_node_text n ON n.node_id=c.id
 WHERE p.parent_chat_message_id=m.id AND coalesce(t.is_thinking,0)=0 AND c.node_type='text')
 FROM messages m JOIN chats h ON h.id=m.parent_chat_id WHERE coalesce(h.is_deleted,0)=0 ORDER BY m.parent_chat_id,m.created_at,m.id`, func(v []string) error {
		if v[0] != chat {
			if err := flush(); err != nil {
				return err
			}
			chat = v[0]
			graph = nil
			rows = nil
		}
		graph = append(graph, branchNode{key: v[1], parent: v[2], enabled: v[3] == "1"})
		rows = append(rows, v)
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}

func (d readerDB) freebuffDesktop() error {
	if !d.has("threads") || !d.has("messages") {
		return nil
	}
	if err := d.rows("SELECT id,COALESCE(project_path,'') FROM threads", func(v []string) error {
		t := d.s.stream(v[0])
		t.identified = true
		if v[1] != "" && t.cwd == "" {
			t.cwd = v[1]
		}
		return nil
	}); err != nil {
		return err
	}
	return d.rows("SELECT thread_id,seq,role,parts_json,ts FROM messages ORDER BY thread_id,seq", func(v []string) error {
		role := roleOf(v[2])
		if role == "" {
			return nil
		}
		parts, err := decodeString(v[3])
		if err != nil {
			return err
		}
		var texts []string
		for _, item := range list(parts) {
			kind := strings.ToLower(str(item, "kind", "type"))
			if kind == "" || kind == "text" || kind == "user_text" || kind == "assistant_text" || kind == "markdown" {
				if body := strings.TrimSpace(str(item, "text", "content")); body != "" {
					texts = append(texts, body)
				}
			}
		}
		if body := strings.Join(texts, "\n"); body != "" {
			d.s.stream(v[0]).public(v[1], role, body, stamp(v[4]), true)
		}
		return nil
	})
}

func (d readerDB) alma() error {
	table := ""
	switch {
	case d.has("chat_messages"):
		table = "chat_messages"
	case d.has("messages"):
		table = "messages"
	default:
		return nil
	}
	pick := func(cands ...string) string {
		for _, c := range cands {
			if d.column(table, c) {
				return c
			}
		}
		return ""
	}
	threadCol := pick("thread_id", "session_id", "conversation_id", "chat_id")
	idCol := pick("id", "message_id", "rowid")
	roleCol := pick("role", "sender")
	bodyCol := pick("message", "content", "parts", "data")
	tsCol := pick("created_at", "timestamp", "ts", "updated_at")
	if threadCol == "" || bodyCol == "" {
		return nil
	}
	if idCol == "" {
		idCol = "rowid"
	}
	roleExpr := "''"
	if roleCol != "" {
		roleExpr = roleCol
	}
	tsExpr := "''"
	orderCol := idCol
	if tsCol != "" {
		tsExpr = tsCol
		orderCol = tsCol + "," + idCol
	}
	query := "SELECT " + threadCol + "," + idCol + "," + roleExpr + "," + tsExpr + "," + bodyCol + " FROM " + table + " ORDER BY " + threadCol + "," + orderCol
	return d.rows(query, func(v []string) error {
		role := roleOf(v[2])
		raw := strings.TrimSpace(v[4])
		if raw == "" {
			return nil
		}
		body := raw
		if strings.HasPrefix(raw, "{") || strings.HasPrefix(raw, "[") {
			if parsed, err := decodeString(raw); err == nil {
				if m := object(parsed); m != nil {
					if role == "" {
						role = roleOf(str(m, "role", "sender"))
					}
					if parts := list(val(m, "parts", "content")); len(parts) > 0 {
						var texts []string
						for _, p := range parts {
							typ := strings.ToLower(str(p, "type", "kind"))
							if typ == "" || typ == "text" {
								if txt := strings.TrimSpace(str(p, "text", "content")); txt != "" {
									texts = append(texts, txt)
								}
							}
						}
						body = strings.Join(texts, "\n")
					} else {
						body = visible(val(m, "content", "text", "message"))
					}
				} else if arr := list(parsed); len(arr) > 0 {
					var texts []string
					for _, p := range arr {
						typ := strings.ToLower(str(p, "type", "kind"))
						if typ == "" || typ == "text" {
							if txt := strings.TrimSpace(str(p, "text", "content")); txt != "" {
								texts = append(texts, txt)
							}
						}
					}
					body = strings.Join(texts, "\n")
				}
			}
		}
		if role == "" || strings.TrimSpace(body) == "" {
			return nil
		}
		d.s.stream(v[0]).public(v[1], role, body, stamp(v[3]), true)
		return nil
	})
}
