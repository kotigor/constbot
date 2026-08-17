// constbot — CLI для администрирования Telegram-канала @const_projects.
// Демона нет: каждая команда — один вызов Bot API. Оператор — Claude.
//
// Журнал data/journal.jsonl — единственная память о запощенном:
// Bot API не умеет читать историю канала, поэтому все действия пишутся туда.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const defaultAPIRoot = "https://api.telegram.org"

type Config struct {
	Token   string
	Chat    string
	APIRoot string
	Root    string // корень проекта: тут лежат .env и data/journal.jsonl
	RootOK  bool   // корень подтверждён (.env с CONST_BOT_TOKEN или CONST_ADMIN_DIR)
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "constbot: "+format+"\n", a...)
	os.Exit(1)
}

func envHasToken(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, ".env"))
	return err == nil && strings.Contains(string(data), "CONST_BOT_TOKEN")
}

// findRoot ищет корень проекта: $CONST_ADMIN_DIR, затем каталог бинарника,
// его родитель, затем cwd — берётся первый с .env, содержащим CONST_BOT_TOKEN
// (произвольный чужой .env корнем не считается).
func findRoot() (string, bool) {
	if d := os.Getenv("CONST_ADMIN_DIR"); d != "" {
		return d, true
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates, exeDir, filepath.Dir(exeDir))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, cwd)
	}
	for _, c := range candidates {
		if envHasToken(c) {
			return c, true
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd, false
	}
	return ".", false
}

func loadEnvFile(root string) {
	data, err := os.ReadFile(filepath.Join(root, ".env"))
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) > 0 && (v[0] == '"' || v[0] == '\'') {
			// значение в кавычках: берём до парной закрывающей
			if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
				v = v[1 : 1+end]
			}
		} else if i := strings.Index(v, "#"); i >= 0 && (i == 0 || v[i-1] == ' ' || v[i-1] == '\t') {
			// инлайн-комментарий не является частью значения
			v = strings.TrimSpace(v[:i])
		}
		if _, exists := os.LookupEnv(k); !exists { // реальное окружение приоритетнее .env
			os.Setenv(k, v)
		}
	}
}

func loadConfig() *Config {
	root, ok := findRoot()
	loadEnvFile(root)
	c := &Config{
		Token:   os.Getenv("CONST_BOT_TOKEN"),
		Chat:    os.Getenv("CONST_CHANNEL"),
		APIRoot: os.Getenv("CONST_API_ROOT"),
		Root:    root,
		RootOK:  ok,
	}
	if c.APIRoot == "" {
		c.APIRoot = defaultAPIRoot
	}
	if c.Token == "" {
		fatal("нет токена: задай CONST_BOT_TOKEN в %s/.env (или укажи корень проекта в CONST_ADMIN_DIR)", root)
	}
	if c.Chat == "" {
		fatal("нет канала: задай CONST_CHANNEL в %s/.env (например, @my_channel или -100…)", root)
	}
	if !c.RootOK {
		fmt.Fprintf(os.Stderr, "constbot: ВНИМАНИЕ — корень проекта не найден (.env с CONST_BOT_TOKEN), журнал пишется в %s\n", c.journalPath())
	}
	return c
}

// ---------- Bot API ----------

type apiError struct {
	Code int
	Desc string
}

func (e *apiError) Error() string { return fmt.Sprintf("Telegram API %d: %s", e.Code, e.Desc) }

type apiResp struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

var httpClient = &http.Client{Timeout: 5 * time.Minute}

func (c *Config) url(method string) string {
	return c.APIRoot + "/bot" + c.Token + "/" + method
}

// redact вырезает токен из транспортных ошибок (url.Error печатает полный URL).
func (c *Config) redact(err error) error {
	if err == nil {
		return nil
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return err // текст от Telegram, токена не содержит
	}
	return errors.New(strings.ReplaceAll(err.Error(), c.Token, "<token>"))
}

// decode разбирает ответ API; второй результат — retry_after в секундах при 429.
func decode(resp *http.Response, err error) (json.RawMessage, int, error) {
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, err
	}
	var r apiResp
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, 0, fmt.Errorf("не JSON-ответ (HTTP %d): %.200s", resp.StatusCode, data)
	}
	if !r.OK {
		retry := 0
		if r.ErrorCode == 429 && r.Parameters.RetryAfter > 0 {
			retry = r.Parameters.RetryAfter
		}
		return nil, retry, &apiError{Code: r.ErrorCode, Desc: r.Description}
	}
	return r.Result, 0, nil
}

// handleRetry решает судьбу 429: короткий flood-wait пересиживаем,
// длинный (>60 с) не жжёт попытки — сразу говорим, когда повторить.
func handleRetry(retry, attempt int, cerr error) (sleep bool, err error) {
	if retry > 60 {
		return false, fmt.Errorf("%v — flood-wait, повтори команду через %d с", cerr, retry)
	}
	if retry > 0 && attempt < 3 {
		fmt.Fprintf(os.Stderr, "constbot: 429, жду %d с…\n", retry)
		time.Sleep(time.Duration(retry) * time.Second)
		return true, nil
	}
	return false, cerr
}

func (c *Config) call(method string, params map[string]any) (json.RawMessage, error) {
	for attempt := 0; ; attempt++ {
		body, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		resp, herr := httpClient.Post(c.url(method), "application/json", bytes.NewReader(body))
		res, retry, cerr := decode(resp, herr)
		if sleep, ferr := handleRetry(retry, attempt, cerr); sleep {
			continue
		} else {
			return res, c.redact(ferr)
		}
	}
}

func (c *Config) callMultipart(method string, fields map[string]string, fileField, filePath string) (json.RawMessage, error) {
	for attempt := 0; ; attempt++ {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, v := range fields {
			if err := w.WriteField(k, v); err != nil {
				return nil, err
			}
		}
		f, err := os.Open(filePath)
		if err != nil {
			return nil, err
		}
		part, err := w.CreateFormFile(fileField, filepath.Base(filePath))
		if err == nil {
			_, err = io.Copy(part, f)
		}
		f.Close()
		if err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		resp, herr := httpClient.Post(c.url(method), w.FormDataContentType(), &buf)
		res, retry, cerr := decode(resp, herr)
		if sleep, ferr := handleRetry(retry, attempt, cerr); sleep {
			continue
		} else {
			return res, c.redact(ferr)
		}
	}
}

// ---------- журнал ----------

type Entry struct {
	TS        string `json:"ts"`
	Action    string `json:"action"` // post | edit | delete | pin | unpin | raw
	MessageID int    `json:"message_id,omitempty"`
	Chat      string `json:"chat,omitempty"`
	Type      string `json:"type,omitempty"` // text | photo | video | document | имя raw-метода
	Text      string `json:"text,omitempty"`
	File      string `json:"file,omitempty"`
	Plain     bool   `json:"plain,omitempty"`
	Preview   bool   `json:"preview,omitempty"`
	Note      string `json:"note,omitempty"`
}

func (c *Config) journalPath() string {
	return filepath.Join(c.Root, "data", "journal.jsonl")
}

func (c *Config) logEntry(e Entry) {
	e.TS = time.Now().Format("2006-01-02 15:04:05")
	e.Chat = c.Chat
	if err := os.MkdirAll(filepath.Dir(c.journalPath()), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "constbot: ВНИМАНИЕ, журнал не записан: %v\n", err)
		return
	}
	f, err := os.OpenFile(c.journalPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "constbot: ВНИМАНИЕ, журнал не записан: %v\n", err)
		return
	}
	defer f.Close()
	b, _ := json.Marshal(e)
	if _, err := f.Write(append(b, '\n')); err != nil {
		fmt.Fprintf(os.Stderr, "constbot: ВНИМАНИЕ, журнал не записан: %v\n", err)
	}
}

func (c *Config) readJournal() []Entry {
	data, err := os.ReadFile(c.journalPath())
	if err != nil {
		return nil
	}
	var out []Entry
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e Entry
		if json.Unmarshal([]byte(line), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

// lastFor возвращает последнюю запись post/edit по message_id в текущем канале
// (записи без chat — legacy, считаем своими).
func (c *Config) lastFor(id int) *Entry {
	var prev *Entry
	entries := c.readJournal()
	for i := range entries {
		e := &entries[i]
		if e.MessageID == id && (e.Action == "post" || e.Action == "edit") &&
			(e.Chat == "" || e.Chat == c.Chat) {
			prev = e
		}
	}
	return prev
}

// ---------- утилиты ----------

// Telegram считает лимиты в UTF-16 code units.
func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// htmlVisible — текст, каким его увидит Telegram после разбора HTML:
// теги выброшены, character references развёрнуты. Лимиты API считаются по нему.
func htmlVisible(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case inTag:
			if r == '>' {
				inTag = false
			}
		case r == '<':
			inTag = true
		default:
			b.WriteRune(r)
		}
	}
	return html.UnescapeString(b.String())
}

func checkLimit(text string, limit int, htmlMode bool) {
	visible := text
	if htmlMode {
		visible = htmlVisible(text)
	}
	if n := utf16Len(visible); n > limit {
		fatal("видимый текст занимает %d ед. UTF-16 при лимите %d — раздели на части", n, limit)
	}
}

func stdinIsTTY() bool {
	st, err := os.Stdin.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func readStdin() string {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		fatal("чтение stdin: %v", err)
	}
	return strings.TrimRight(string(data), "\n")
}

// readText: текст — ровно ОДИН аргумент, "-" или stdin. Лишние аргументы —
// ошибка (обычно это флаги, поставленные после текста: flag их уже не разбирает).
func readText(args []string, allowEmpty bool) string {
	switch len(args) {
	case 0:
		if stdinIsTTY() {
			if allowEmpty {
				return ""
			}
			fatal("текст не передан: дай его одним аргументом или через stdin (constbot post - < файл)")
		}
		return readStdin()
	case 1:
		if args[0] == "-" {
			return readStdin()
		}
		return args[0]
	default:
		fatal("лишние аргументы после текста: %q\nФлаги ставь ПЕРЕД текстом; текст передавай ОДНИМ аргументом (в кавычках) или через stdin", args[1:])
		return ""
	}
}

// parseFlags — flag.Parse с внятной ошибкой: типовой случай — текст,
// начинающийся с «-» (маркированный список), принят за неизвестный флаг.
func parseFlags(fs *flag.FlagSet, args []string) {
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		fatal("разбор аргументов: %v\nПодсказки: флаги ставь ПЕРЕД текстом; текст, начинающийся с «-», передавай через stdin (constbot post - < файл) или после разделителя --", err)
	}
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func (c *Config) msgLink(id int) string {
	if strings.HasPrefix(c.Chat, "@") {
		return fmt.Sprintf("https://t.me/%s/%d", c.Chat[1:], id)
	}
	return ""
}

func parseID(s string) int {
	id, err := strconv.Atoi(s)
	if err != nil || id <= 0 {
		fatal("message_id должен быть положительным числом, получено %q", s)
	}
	return id
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// ---------- команды ----------

func cmdPost(c *Config, args []string) {
	fs := flag.NewFlagSet("post", flag.ContinueOnError)
	photo := fs.String("photo", "", "фото: путь к файлу, URL или file_id")
	video := fs.String("video", "", "видео: путь к файлу, URL или file_id")
	doc := fs.String("doc", "", "документ: путь к файлу, URL или file_id")
	silent := fs.Bool("silent", false, "без уведомления подписчикам")
	preview := fs.Bool("preview", false, "включить превью ссылок (по умолчанию выключено)")
	plain := fs.Bool("plain", false, "не парсить HTML-разметку")
	pin := fs.Bool("pin", false, "закрепить после отправки (тихо)")
	parseFlags(fs, args)

	media, mtype, mfield := "", "text", ""
	switch {
	case *photo != "":
		media, mtype, mfield = *photo, "photo", "photo"
	case *video != "":
		media, mtype, mfield = *video, "video", "video"
	case *doc != "":
		media, mtype, mfield = *doc, "document", "document"
	}

	text := readText(fs.Args(), mtype != "text") // медиа можно слать без подписи
	if mtype == "text" && text == "" {
		fatal("пустой пост: передай текст аргументом или через stdin")
	}
	limit := 4096
	if mtype != "text" {
		limit = 1024
	}
	checkLimit(text, limit, !*plain)

	// опечатка в пути не должна молча превращаться в «file_id»
	if media != "" && !fileExists(media) &&
		!strings.HasPrefix(media, "http://") && !strings.HasPrefix(media, "https://") &&
		strings.ContainsAny(media, "/.") {
		fatal("файл не найден: %s (в file_id не бывает «/» и «.», в URL нужен префикс http)", media)
	}

	var res json.RawMessage
	var err error
	if mtype == "text" {
		params := map[string]any{
			"chat_id":              c.Chat,
			"text":                 text,
			"link_preview_options": map[string]any{"is_disabled": !*preview},
		}
		if !*plain {
			params["parse_mode"] = "HTML"
		}
		if *silent {
			params["disable_notification"] = true
		}
		res, err = c.call("sendMessage", params)
	} else {
		method := "send" + strings.ToUpper(mtype[:1]) + mtype[1:]
		if fileExists(media) {
			fields := map[string]string{"chat_id": c.Chat}
			if text != "" {
				fields["caption"] = text
				if !*plain {
					fields["parse_mode"] = "HTML"
				}
			}
			if *silent {
				fields["disable_notification"] = "true"
			}
			res, err = c.callMultipart(method, fields, mfield, media)
		} else {
			params := map[string]any{"chat_id": c.Chat, mfield: media}
			if text != "" {
				params["caption"] = text
				if !*plain {
					params["parse_mode"] = "HTML"
				}
			}
			if *silent {
				params["disable_notification"] = true
			}
			res, err = c.call(method, params)
		}
	}
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			fatal("%v", err)
		}
		// транспортная ошибка: Telegram мог успеть принять пост — фиксируем «сироту»
		c.logEntry(Entry{Action: "post", Type: mtype, Text: text, File: media,
			Note: "НЕ ПОДТВЕРЖДЁН: сетевая ошибка при отправке, пост мог уйти в канал"})
		fatal("сетевая ошибка: %v\nВНИМАНИЕ: пост МОГ уйти — проверь канал глазами; если ушёл, допиши message_id в журнал", err)
	}

	var msg struct {
		MessageID int `json:"message_id"`
	}
	if err := json.Unmarshal(res, &msg); err != nil || msg.MessageID == 0 {
		c.logEntry(Entry{Action: "post", Type: mtype, Text: text, File: media,
			Note: "message_id не разобран из ответа API"})
		fatal("отправлено, но не удалось разобрать message_id из ответа: %s", res)
	}
	c.logEntry(Entry{Action: "post", MessageID: msg.MessageID, Type: mtype, Text: text,
		File: media, Plain: *plain, Preview: *preview})
	fmt.Printf("ok message_id=%d %s\n", msg.MessageID, c.msgLink(msg.MessageID))

	if *pin {
		if _, err := c.call("pinChatMessage", map[string]any{
			"chat_id": c.Chat, "message_id": msg.MessageID, "disable_notification": true,
		}); err != nil {
			fatal("пост отправлен (message_id=%d), но закрепить не удалось: %v", msg.MessageID, err)
		}
		c.logEntry(Entry{Action: "pin", MessageID: msg.MessageID})
		fmt.Println("pinned")
	}
}

func cmdEdit(c *Config, args []string) {
	fs := flag.NewFlagSet("edit", flag.ContinueOnError)
	plain := fs.Bool("plain", false, "не парсить HTML-разметку")
	preview := fs.Bool("preview", false, "включить превью ссылок")
	caption := fs.Bool("caption", false, "принудительно править подпись медиа")
	parseFlags(fs, args)
	rest := fs.Args()
	if len(rest) < 1 {
		fatal("usage: constbot edit [--caption] <message_id> [текст|-]")
	}
	id := parseID(rest[0])
	text := readText(rest[1:], false)
	if text == "" {
		fatal("пустой текст")
	}

	// Тип и атрибуты сообщения восстанавливаем из журнала; явные флаги важнее.
	prev := c.lastFor(id)
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	isCaption := *caption
	if !isCaption && prev != nil && prev.Type != "" {
		isCaption = prev.Type != "text"
	}
	usePlain := *plain
	if !explicit["plain"] && prev != nil {
		usePlain = prev.Plain
	}
	usePreview := *preview
	if !explicit["preview"] && prev != nil {
		usePreview = prev.Preview
	}

	method := "editMessageText"
	limit := 4096
	mtype := "text"
	params := map[string]any{"chat_id": c.Chat, "message_id": id}
	if isCaption {
		method, limit = "editMessageCaption", 1024
		mtype = "caption"
		if prev != nil && prev.Type != "" && prev.Type != "text" {
			mtype = prev.Type // сохраняем исходный тип медиа для следующих edit
		}
		params["caption"] = text
	} else {
		params["text"] = text
		params["link_preview_options"] = map[string]any{"is_disabled": !usePreview}
	}
	checkLimit(text, limit, !usePlain)
	if !usePlain {
		params["parse_mode"] = "HTML"
	}
	if _, err := c.call(method, params); err != nil {
		fatal("%v", err)
	}
	c.logEntry(Entry{Action: "edit", MessageID: id, Type: mtype, Text: text,
		Plain: usePlain, Preview: usePreview})
	fmt.Printf("ok edited message_id=%d %s\n", id, c.msgLink(id))
}

func cmdDelete(c *Config, args []string) {
	if len(args) < 1 {
		fatal("usage: constbot delete <message_id>")
	}
	id := parseID(args[0])
	if _, err := c.call("deleteMessage", map[string]any{"chat_id": c.Chat, "message_id": id}); err != nil {
		fatal("%v", err)
	}
	c.logEntry(Entry{Action: "delete", MessageID: id})
	fmt.Printf("ok deleted message_id=%d\n", id)
}

func cmdPin(c *Config, args []string) {
	fs := flag.NewFlagSet("pin", flag.ContinueOnError)
	loud := fs.Bool("loud", false, "с уведомлением подписчикам")
	parseFlags(fs, args)
	rest := fs.Args()
	if len(rest) < 1 {
		fatal("usage: constbot pin [--loud] <message_id>")
	}
	id := parseID(rest[0])
	if _, err := c.call("pinChatMessage", map[string]any{
		"chat_id": c.Chat, "message_id": id, "disable_notification": !*loud,
	}); err != nil {
		fatal("%v", err)
	}
	c.logEntry(Entry{Action: "pin", MessageID: id})
	fmt.Printf("ok pinned message_id=%d\n", id)
}

func cmdUnpin(c *Config, args []string) {
	if len(args) < 1 {
		fatal("usage: constbot unpin <message_id|all>")
	}
	if args[0] == "all" {
		if _, err := c.call("unpinAllChatMessages", map[string]any{"chat_id": c.Chat}); err != nil {
			fatal("%v", err)
		}
		c.logEntry(Entry{Action: "unpin", Text: "all"})
		fmt.Println("ok unpinned all")
		return
	}
	id := parseID(args[0])
	if _, err := c.call("unpinChatMessage", map[string]any{"chat_id": c.Chat, "message_id": id}); err != nil {
		fatal("%v", err)
	}
	c.logEntry(Entry{Action: "unpin", MessageID: id})
	fmt.Printf("ok unpinned message_id=%d\n", id)
}

func cmdInfo(c *Config) {
	me, err := c.call("getMe", map[string]any{})
	if err != nil {
		fatal("getMe: %v", err)
	}
	var bot struct {
		ID        int64  `json:"id"`
		Username  string `json:"username"`
		FirstName string `json:"first_name"`
	}
	json.Unmarshal(me, &bot)

	chat, err := c.call("getChat", map[string]any{"chat_id": c.Chat})
	if err != nil {
		fatal("getChat: %v", err)
	}
	var ch struct {
		ID       int64  `json:"id"`
		Title    string `json:"title"`
		Username string `json:"username"`
		Type     string `json:"type"`
	}
	json.Unmarshal(chat, &ch)

	count := "?"
	if cnt, err := c.call("getChatMemberCount", map[string]any{"chat_id": c.Chat}); err == nil {
		count = string(cnt)
	}

	fmt.Printf("бот:         @%s (%s, id %d)\n", bot.Username, bot.FirstName, bot.ID)
	fmt.Printf("канал:       %s (@%s, id %d, %s)\n", ch.Title, ch.Username, ch.ID, ch.Type)
	fmt.Printf("подписчиков: %s\n", count)
	fmt.Printf("api:         %s\n", c.APIRoot)
	fmt.Printf("журнал:      %s (%d записей)\n", c.journalPath(), len(c.readJournal()))
}

func cmdHistory(c *Config, args []string) {
	n := 20
	if len(args) > 0 {
		v, err := strconv.Atoi(args[0])
		if err != nil || v <= 0 {
			fatal("usage: constbot history [N]")
		}
		n = v
	}
	entries := c.readJournal()
	if len(entries) == 0 {
		fmt.Println("журнал пуст")
		return
	}
	if len(entries) > n {
		entries = entries[len(entries)-n:]
	}
	for _, e := range entries {
		t := truncRunes(strings.ReplaceAll(e.Text, "\n", " ⏎ "), 100)
		line := fmt.Sprintf("%s  %-6s #%d", e.TS, e.Action, e.MessageID)
		if e.Type != "" && e.Type != "text" {
			line += " [" + e.Type + "]"
		}
		if e.Chat != "" && e.Chat != c.Chat {
			line += " (канал " + e.Chat + ")"
		}
		if t != "" {
			line += "  " + t
		}
		if e.Note != "" {
			line += "  ⚠ " + e.Note
		}
		fmt.Println(line)
	}
}

var mutatingPrefixes = []string{"send", "edit", "delete", "pin", "unpin", "forward", "copy", "stop"}

func cmdRaw(c *Config, args []string) {
	if len(args) < 1 {
		fatal("usage: constbot raw <метод> [JSON-параметры|-]")
	}
	method := args[0]
	params := map[string]any{}
	if len(args) > 1 {
		raw := args[1]
		if raw == "-" {
			raw = readStdin()
		}
		if err := json.Unmarshal([]byte(raw), &params); err != nil {
			fatal("параметры должны быть JSON-объектом: %v", err)
		}
	}
	res, err := c.call(method, params)
	if err != nil {
		fatal("%v", err)
	}

	// мутирующие raw-вызовы тоже фиксируем в журнале — он единственная память
	lm := strings.ToLower(method)
	for _, p := range mutatingPrefixes {
		if strings.HasPrefix(lm, p) {
			id := 0
			var msg struct {
				MessageID int `json:"message_id"`
			}
			if json.Unmarshal(res, &msg) == nil && msg.MessageID != 0 {
				id = msg.MessageID
			} else if v, ok := params["message_id"].(float64); ok {
				id = int(v)
			}
			pj, _ := json.Marshal(params)
			c.logEntry(Entry{Action: "raw", MessageID: id, Type: method, Text: truncRunes(string(pj), 300)})
			break
		}
	}

	var pretty bytes.Buffer
	if json.Indent(&pretty, res, "", "  ") == nil {
		fmt.Println(pretty.String())
	} else {
		fmt.Println(string(res))
	}
}

func usage() {
	fmt.Print(`constbot — управление Telegram-каналом (без демона, каждая команда = вызов Bot API)

Команды:
  post   [--photo|--video|--doc <файл|url|file_id>] [--silent] [--preview] [--plain] [--pin] <текст|->
         Опубликовать пост. Текст — HTML-разметка, ОДНИМ аргументом; "-" = читать stdin.
  edit   [--caption] [--plain] [--preview] <message_id> <текст|->
         Изменить пост (тип и атрибуты plain/preview берутся из журнала, флаги их переопределяют).
  delete <message_id>            Удалить пост.
  pin    [--loud] <message_id>   Закрепить (по умолчанию тихо).
  unpin  <message_id|all>        Открепить.
  info                           Бот, канал, число подписчиков, журнал.
  history [N]                    Последние N записей журнала (по умолчанию 20).
  raw    <метод> [JSON|-]        Любой метод Bot API (мутирующие вызовы журналируются автоматически).

Правила аргументов:
  * Флаги — строго ПЕРЕД текстом (после первого позиционного аргумента флаги не разбираются).
  * Многострочный текст и текст, начинающийся с «-», — через stdin (constbot post - < файл)
    или после разделителя --.

Конфиг: .env в корне проекта — CONST_BOT_TOKEN (обязателен), CONST_CHANNEL, CONST_API_ROOT;
корень можно задать явно через CONST_ADMIN_DIR.
Журнал: data/journal.jsonl — вся память о запощенном, не удалять.
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		usage()
		return
	}
	c := loadConfig()
	switch cmd {
	case "post":
		cmdPost(c, args)
	case "edit":
		cmdEdit(c, args)
	case "delete", "del":
		cmdDelete(c, args)
	case "pin":
		cmdPin(c, args)
	case "unpin":
		cmdUnpin(c, args)
	case "info":
		cmdInfo(c)
	case "history":
		cmdHistory(c, args)
	case "raw":
		cmdRaw(c, args)
	default:
		fatal("неизвестная команда %q (constbot help)", cmd)
	}
}
