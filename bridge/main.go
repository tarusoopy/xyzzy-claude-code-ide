// xyzzy-claude-bridge: Claude Code CLI と xyzzy をつなぐ中継プログラム。
//
//	Claude Code CLI ──WebSocket(MCP / IDE プロトコル)── このプログラム ──標準入出力── xyzzy
//
// xyzzy から受け取るもの(標準入力): 1 行 1 個の JSON オブジェクト
//
//	{"op":"selection","filePath":..,"text":..,"startLine":..,"startChar":..,"endLine":..,"endChar":..}
//	{"op":"at","filePath":..,"lineStart":..,"lineEnd":..}
//	{"op":"result","id":N,"content":["..",".."]}
//	{"op":"error","id":N,"message":".."}
//	{"op":"quit"}
//	行番号・桁はすべて 0 始まり。
//
// xyzzy へ送るもの(標準出力): 1 行 1 個の S 式。文字列中の改行は \n で表す。
//
//	(:ready PORT "lockfile" "workspace")
//	(:connected) / (:disconnected)
//	(:open-file "path" startLine endLine)        ; 行は 1 始まり、0 は指定なし
//	(:open-diff ID "old" "new" "tab" "contents" "diff")
//	(:close-tab "tab")
//	(:close-all-diffs ID)
//	;ログ                                          ; 先頭が ; の行はログ
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const ideName = "xyzzy"
const version = "0.1.1"

type pending struct {
	conn *wsConn
	id   json.RawMessage
	kind string
	tab  string
}

type bridge struct {
	workspace string
	token     string

	outMu sync.Mutex
	out   io.Writer

	mu      sync.Mutex
	client  *wsConn
	pend    map[int]*pending
	nextID  int
	lastSel map[string]any
}

func main() {
	ws := flag.String("workspace", "", "ワークスペースのフォルダ")
	port := flag.Int("port", 0, "待ち受けポート (0 なら自動)")
	flag.Parse()
	if *ws == "" {
		d, _ := os.Getwd()
		*ws = d
	}
	abs, err := filepath.Abs(*ws)
	if err == nil {
		*ws = abs
	}

	b := &bridge{workspace: longPath(filepath.Clean(*ws)), out: os.Stdout, pend: map[int]*pending{}}
	b.token = randomHex(16)

	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(*port))
	if err != nil {
		b.logf("待ち受けに失敗しました: %v", err)
		os.Exit(1)
	}
	p := ln.Addr().(*net.TCPAddr).Port

	lock, err := b.writeLock(p)
	if err != nil {
		b.logf("lock ファイルを作れませんでした: %v", err)
		os.Exit(1)
	}
	defer os.Remove(lock)

	b.emit(":ready", p, lock, b.workspace)
	b.logf("xyzzy-claude-bridge %s: 127.0.0.1:%d で待ち受け中 (workspace=%s)", version, p, b.workspace)

	go b.acceptLoop(ln)
	b.stdinLoop() // xyzzy が終了するか quit が来るまで戻らない
	ln.Close()
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

// ---- lock ファイル ----

func lockDir() (string, error) {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, "ide"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", "ide"), nil
}

func (b *bridge) writeLock(port int) (string, error) {
	dir, err := lockDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	cleanStaleLocks(dir)
	data, _ := json.Marshal(map[string]any{
		"pid":              os.Getpid(),
		"workspaceFolders": []string{b.workspace},
		"ideName":          ideName,
		"transport":        "ws",
		"authToken":        b.token,
	})
	path := filepath.Join(dir, strconv.Itoa(port)+".lock")
	return path, os.WriteFile(path, data, 0o600)
}

// 前回 xyzzy ごと強制終了したときなどに残った、自分(ideName=xyzzy)の lock だけを消す。
func cleanStaleLocks(dir string) {
	files, _ := filepath.Glob(filepath.Join(dir, "*.lock"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var l struct {
			PID     int    `json:"pid"`
			IDEName string `json:"ideName"`
		}
		if json.Unmarshal(data, &l) != nil || l.IDEName != ideName {
			continue
		}
		if !pidAlive(l.PID) {
			os.Remove(f)
		}
	}
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid) // Windows では存在しない PID ならエラーになる
	if err != nil {
		return false
	}
	p.Release()
	return true
}

// ---- xyzzy への出力 ----

func lispString(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var sb strings.Builder
	sb.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			sb.WriteString(`\\`)
		case '"':
			sb.WriteString(`\"`)
		case '\n':
			sb.WriteString(`\n`)
		default:
			sb.WriteRune(r)
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

// emit は (:tag arg ...) を 1 行で出力する。引数は string / int のみ。
func (b *bridge) emit(tag string, args ...any) {
	var sb strings.Builder
	sb.WriteString("(" + tag)
	for _, a := range args {
		sb.WriteByte(' ')
		switch v := a.(type) {
		case string:
			sb.WriteString(lispString(v))
		case int:
			sb.WriteString(strconv.Itoa(v))
		default:
			sb.WriteString(lispString(fmt.Sprint(v)))
		}
	}
	sb.WriteString(")\n")
	b.outMu.Lock()
	io.WriteString(b.out, sb.String())
	b.outMu.Unlock()
}

func (b *bridge) logf(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	s = strings.ReplaceAll(s, "\n", " ")
	b.outMu.Lock()
	io.WriteString(b.out, ";"+s+"\n")
	b.outMu.Unlock()
}

// ---- WebSocket 側 ----

func (b *bridge) acceptLoop(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go b.serve(c)
	}
}

func (b *bridge) serve(c net.Conn) {
	w, err := handshake(c, b.token)
	if err != nil {
		b.logf("接続を拒否しました (%s): %v", c.RemoteAddr(), err)
		c.Close()
		return
	}
	b.mu.Lock()
	old := b.client
	b.client = w
	b.mu.Unlock()
	if old != nil {
		old.Close()
	}
	b.logf("Claude Code が接続しました")
	b.emit(":connected")

	for {
		msg, err := w.ReadMessage()
		if err != nil {
			break
		}
		b.handleRPC(w, msg)
	}
	w.Close()

	b.mu.Lock()
	current := b.client == w
	if current {
		b.client = nil
	}
	for id, p := range b.pend {
		if p.conn == w {
			delete(b.pend, id)
		}
	}
	b.mu.Unlock()
	if current {
		b.logf("Claude Code との接続が切れました")
		b.emit(":disconnected")
	}
}

type rpcMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func isNullID(id json.RawMessage) bool {
	s := strings.TrimSpace(string(id))
	return s == "" || s == "null"
}

func (b *bridge) send(w *wsConn, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		b.logf("JSON 変換エラー: %v", err)
		return
	}
	if err := w.WriteText(data); err != nil {
		b.logf("送信エラー: %v", err)
	}
}

func (b *bridge) reply(w *wsConn, id json.RawMessage, result any) {
	b.send(w, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (b *bridge) replyError(w *wsConn, id json.RawMessage, code int, msg string) {
	b.send(w, map[string]any{"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": msg}})
}

func textContent(texts ...string) map[string]any {
	c := make([]map[string]string, 0, len(texts))
	for _, t := range texts {
		c = append(c, map[string]string{"type": "text", "text": t})
	}
	return map[string]any{"content": c}
}

func (b *bridge) handleRPC(w *wsConn, data []byte) {
	var m rpcMsg
	if err := json.Unmarshal(data, &m); err != nil {
		b.logf("JSON を解釈できません: %v", err)
		return
	}
	if m.Method == "" {
		return // こちらから要求は出さないので、応答は無視
	}
	if isNullID(m.ID) { // 通知
		switch m.Method {
		case "ide_connected":
			b.logf("ide_connected: %s", string(m.Params))
		default:
			b.logf("通知 %s", m.Method)
		}
		return
	}
	switch m.Method {
	case "initialize":
		b.reply(w, m.ID, map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities": map[string]any{
				"tools":   map[string]any{"listChanged": true},
				"prompts": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{"name": "xyzzy-claude-bridge", "version": version},
		})
	case "tools/list":
		b.reply(w, m.ID, map[string]any{"tools": toolList()})
	case "prompts/list":
		b.reply(w, m.ID, map[string]any{"prompts": []any{}})
	case "resources/list":
		b.reply(w, m.ID, map[string]any{"resources": []any{}})
	case "ping":
		b.reply(w, m.ID, map[string]any{})
	case "tools/call":
		var p struct {
			Name      string                     `json:"name"`
			Arguments map[string]json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			b.replyError(w, m.ID, -32602, "Invalid params")
			return
		}
		b.logf("tools/call %s", p.Name)
		b.callTool(w, m.ID, p.Name, p.Arguments)
	default:
		b.replyError(w, m.ID, -32601, "Method not found: "+m.Method)
	}
}

func schema(props map[string]string, required ...string) map[string]any {
	ps := map[string]any{}
	for k, t := range props {
		ps[k] = map[string]string{"type": t}
	}
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": ps, "required": required}
}

func toolList() []map[string]any {
	return []map[string]any{
		{"name": "openFile", "description": "Open a file in the editor and optionally move to a line range",
			"inputSchema": schema(map[string]string{"filePath": "string", "startLine": "integer", "endLine": "integer",
				"startText": "string", "endText": "string"}, "filePath")},
		{"name": "openDiff", "description": "Open a diff view comparing old and new file contents",
			"inputSchema": schema(map[string]string{"old_file_path": "string", "new_file_path": "string",
				"new_file_contents": "string", "tab_name": "string"},
				"old_file_path", "new_file_path", "new_file_contents", "tab_name")},
		{"name": "close_tab", "description": "Close a tab/buffer",
			"inputSchema": schema(map[string]string{"tab_name": "string", "path": "string"})},
		{"name": "closeAllDiffTabs", "description": "Close all open diff tabs",
			"inputSchema": schema(map[string]string{})},
		{"name": "getDiagnostics", "description": "Get language diagnostics from the editor",
			"inputSchema": schema(map[string]string{"uri": "string"})},
		{"name": "getCurrentSelection", "description": "Get the current text selection in the editor",
			"inputSchema": schema(map[string]string{})},
		{"name": "getLatestSelection", "description": "Get the most recent text selection in the editor",
			"inputSchema": schema(map[string]string{})},
		{"name": "getWorkspaceFolders", "description": "Get the workspace folders open in the editor",
			"inputSchema": schema(map[string]string{})},
	}
}

func argString(a map[string]json.RawMessage, k string) string {
	var s string
	if v, ok := a[k]; ok {
		json.Unmarshal(v, &s)
	}
	return s
}

func argInt(a map[string]json.RawMessage, k string) int {
	var f float64
	if v, ok := a[k]; ok {
		json.Unmarshal(v, &f)
	}
	return int(f)
}

func (b *bridge) addPending(w *wsConn, id json.RawMessage, kind, tab string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextID++
	b.pend[b.nextID] = &pending{conn: w, id: id, kind: kind, tab: tab}
	return b.nextID
}

func (b *bridge) callTool(w *wsConn, id json.RawMessage, name string, a map[string]json.RawMessage) {
	switch name {
	case "openFile":
		path := argString(a, "filePath")
		if path == "" {
			b.replyError(w, id, -32602, "filePath is required")
			return
		}
		b.emit(":open-file", path, argInt(a, "startLine"), argInt(a, "endLine"))
		b.reply(w, id, textContent("FILE_OPENED"))

	case "openDiff":
		oldPath := argString(a, "old_file_path")
		newPath := argString(a, "new_file_path")
		contents := argString(a, "new_file_contents")
		tab := argString(a, "tab_name")
		if oldPath == "" || newPath == "" || tab == "" {
			b.replyError(w, id, -32602, "Missing required parameters for openDiff")
			return
		}
		oldText := ""
		note := ""
		if data, err := os.ReadFile(oldPath); err == nil {
			if !utf8.Valid(data) {
				note = "注意: 元ファイルが UTF-8 ではないため、差分表示が崩れている可能性があります\n"
			}
			oldText = string(data)
		} else {
			note = "(新しいファイルです)\n"
		}
		d := note + unifiedDiff(oldText, contents, oldPath, newPath)
		n := b.addPending(w, id, "openDiff", tab)
		b.emit(":open-diff", n, oldPath, newPath, tab, contents, d)
		// 応答はユーザーが xyzzy で採用/却下したときに返す

	case "close_tab":
		tab := argString(a, "tab_name")
		// まだ返事をしていない差分なら、却下として返しておく
		b.mu.Lock()
		for k, p := range b.pend {
			if p.kind == "openDiff" && p.tab == tab {
				delete(b.pend, k)
				go b.reply(p.conn, p.id, textContent("DIFF_REJECTED", tab))
			}
		}
		b.mu.Unlock()
		b.emit(":close-tab", tab)
		b.reply(w, id, textContent("TAB_CLOSED"))

	case "closeAllDiffTabs":
		n := b.addPending(w, id, "closeAllDiffTabs", "")
		b.emit(":close-all-diffs", n)

	case "getDiagnostics":
		b.reply(w, id, textContent("[]"))

	case "getCurrentSelection", "getLatestSelection":
		b.mu.Lock()
		sel := b.lastSel
		b.mu.Unlock()
		if sel == nil {
			sel = map[string]any{"success": false, "message": "No active editor found"}
		}
		data, _ := json.Marshal(sel)
		b.reply(w, id, textContent(string(data)))

	case "getWorkspaceFolders":
		data, _ := json.Marshal(map[string]any{
			"success":  true,
			"folders":  []map[string]string{{"name": filepath.Base(b.workspace), "path": b.workspace, "uri": fileURL(b.workspace)}},
			"rootPath": b.workspace,
		})
		b.reply(w, id, textContent(string(data)))

	default:
		b.replyError(w, id, -32601, "Unknown tool: "+name)
	}
}

func fileURL(p string) string {
	p = filepath.ToSlash(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + p
}

// ---- xyzzy 側(標準入力) ----

type xyzzyMsg struct {
	Op        string   `json:"op"`
	ID        int      `json:"id"`
	Content   []string `json:"content"`
	Message   string   `json:"message"`
	FilePath  string   `json:"filePath"`
	Text      string   `json:"text"`
	StartLine int      `json:"startLine"`
	StartChar int      `json:"startChar"`
	EndLine   int      `json:"endLine"`
	EndChar   int      `json:"endChar"`
	LineStart int      `json:"lineStart"`
	LineEnd   int      `json:"lineEnd"`
}

func (b *bridge) notify(method string, params any) {
	b.mu.Lock()
	w := b.client
	b.mu.Unlock()
	if w == nil {
		return
	}
	b.send(w, map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (b *bridge) stdinLoop() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1024*1024), maxMessageSize)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m xyzzyMsg
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			b.logf("xyzzy からの行を解釈できません: %v", err)
			continue
		}
		switch m.Op {
		case "quit":
			return
		case "selection":
			path := filepath.FromSlash(m.FilePath)
			params := map[string]any{
				"text":     m.Text,
				"filePath": path,
				"fileUrl":  fileURL(path),
				"selection": map[string]any{
					"start":   map[string]int{"line": m.StartLine, "character": m.StartChar},
					"end":     map[string]int{"line": m.EndLine, "character": m.EndChar},
					"isEmpty": m.StartLine == m.EndLine && m.StartChar == m.EndChar,
				},
			}
			b.mu.Lock()
			sel := map[string]any{"success": true}
			for k, v := range params {
				sel[k] = v
			}
			b.lastSel = sel
			b.mu.Unlock()
			b.notify("selection_changed", params)
		case "at":
			b.notify("at_mentioned", map[string]any{
				"filePath":  filepath.FromSlash(m.FilePath),
				"lineStart": m.LineStart,
				"lineEnd":   m.LineEnd,
			})
		case "result", "error":
			b.mu.Lock()
			p := b.pend[m.ID]
			delete(b.pend, m.ID)
			b.mu.Unlock()
			if p == nil {
				continue // close_tab などで既に返事済み
			}
			if m.Op == "error" {
				b.replyError(p.conn, p.id, -32603, m.Message)
			} else {
				b.reply(p.conn, p.id, textContent(m.Content...))
			}
		default:
			b.logf("不明な op: %s", m.Op)
		}
	}
}
