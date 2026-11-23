package main

import (
	"bufio"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Строка-путь: "C:\..." или "C:/..." или UNC "\\..." или "/..." (для тестов на Linux).
var pathLineRe = regexp.MustCompile(`(?i)^([A-Za-z]:[\\/]|\\\\|/|sftp://)`)

// Игнорируется всегда (имена в нижнем регистре, маски path.Match).
var defaultIgnore = []string{
	"$recycle.bin", "system volume information", "desktop.ini", "thumbs.db",
	"~$*", "*.tmp", ".lsx-*", ".localsynctrash",
}

type Endpoint struct {
	Raw    string // как записано в конфиге
	Dir    string // папка (для файла — родительская) в нотации файловой системы пути
	Mask   string // маска файлов, если путь вида C:\Docs\*.pdf
	File   string // имя файла, если правило в файловом режиме
	Conn   string // имя SSH/SFTP-подключения ("" — локальный диск)
	IsFile bool   // источник резерва — отдельный файл
	FS     FileFS // файловая система пути (подставляется движком перед проходом)
}

// parse разбирает строку пути: локальный путь Windows или sftp://подключение/путь.
func (e *Endpoint) parse() {
	e.Mask, e.File, e.Conn, e.IsFile = "", "", "", false
	if len(e.Raw) >= 7 && strings.EqualFold(e.Raw[:7], "sftp://") {
		name, p, _ := strings.Cut(e.Raw[7:], "/")
		e.Conn = name
		p = path.Clean("/" + p)
		e.Dir = p
		if base := path.Base(p); strings.ContainsAny(base, "*?") {
			e.Mask, e.Dir = base, path.Dir(p)
		}
		return
	}
	p := filepath.Clean(e.Raw)
	e.Dir = p
	if base := filepath.Base(p); strings.ContainsAny(base, "*?") {
		e.Mask, e.Dir = base, filepath.Dir(p)
	}
}

func statEP(e *Endpoint) (fs.FileInfo, error) {
	if e.FS != nil {
		return e.FS.Stat(e.Dir)
	}
	if e.Conn != "" {
		return nil, fs.ErrNotExist
	}
	return os.Stat(e.Dir)
}

func (e *Endpoint) splitFile() {
	e.IsFile = true
	if e.Conn != "" {
		e.File, e.Dir = path.Base(e.Dir), path.Dir(e.Dir)
		return
	}
	e.File, e.Dir = filepath.Base(e.Dir), filepath.Dir(e.Dir)
}

type Rule struct {
	Name         string
	Mode         string // twoway | oneway
	Master       int    // для oneway, индекс (с 0)
	Conflict     string // auto | ask
	Notify       bool
	Ignore       []string
	TrashDays    int // -1 без корзины, 0 бессрочно, N дней
	Scan         int // секунд, 0 — выключено
	Recursive    bool
	MaxDeletePct int
	DeleteExtra  bool
	Enabled      bool
	Marker       bool         // маркер-файл в папках (по умолчанию да)
	NoMarker     map[int]bool // пути (с 0), для которых маркер отключён
	Remote       map[int]bool // сетевые диски (sshfs-win, SMB): события не используем, нужны таймауты
	Cloud        map[int]bool // облака через rclone mount: время изменения ненадёжно, сравниваем по размеру
	MtimeTol     int          // допуск сравнения времени изменения, секунд
	Timeout      int          // сколько секунд ждать ответа удалённого диска (0 — по умолчанию для типа)
	Watch        bool         // мгновенное слежение за изменениями
	ScanSet      bool         // scan задан явно
	Debounce     int          // мс, пауза накопления событий
	TrashPlace   string       // folder | work | абсолютный путь ("" — взять из [Settings])
	TempMode     string       // prefix | work ("" — из [Settings])
	DirectKB     int          // файлы не больше этого размера пишутся сразу, без временного файла (-1 — из [Settings])
	workDir      string
	Source       map[int]bool  // режим backup: пути-источники (остальные — резервные папки)
	KeepMax      int           // режим backup: сколько версий хранить (0 — без ограничения)
	KeepAge      time.Duration // режим backup: версии старше удаляются (0 — без ограничения)
	Retention    string        // or | and — как сочетать ограничения по количеству и возрасту
	Archive      string        // none | zip — сжимать прежние версии
	ArchiveAfter time.Duration // сжимать версии старше этого возраста (0 — сразу)
	Deleted      string        // keep | version — что делать с резервной копией удалённого источника
	SubDirs      string        // auto | always | never — отдельная подпапка в резерве для каждого источника
	attrWarned   atomic.Bool
	caseMode     string // fold | exact | mapped (см. casemap.go)
	Desc         string // аннотация (ключ description)
	Explicit     []KV   // явно заданные опции в порядке файла
	Endpoints    []*Endpoint

	Masks    []string
	FileMode bool
	Err      string
}

// KV — пара «ключ=значение» с сохранением порядка.
type KV struct {
	K string `json:"k"`
	V string `json:"v"`
}

type Config struct {
	Conns         []*Connection
	WorkDir       string
	Header        []string // комментарии в начале файла
	SettingsOrder []string
	Settings      map[string]string
	Rules         []*Rule
	Warnings      []string
}

func newRule(name string) *Rule {
	return &Rule{
		Name: name, Mode: "twoway", Conflict: "auto", Notify: true,
		TrashDays: 30, Scan: 60, Recursive: true, MaxDeletePct: 50,
		DeleteExtra: true, Enabled: true, Marker: true, Watch: true, Debounce: 1500,
		NoMarker: map[int]bool{}, Remote: map[int]bool{}, Cloud: map[int]bool{}, MtimeTol: 2, DirectKB: -1,
		Source: map[int]bool{}, Retention: "or", Archive: "none", Deleted: "keep", SubDirs: "auto",
	}
}

func parseBool(v string) (bool, bool) {
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on", "да":
		return true, true
	case "0", "false", "no", "off", "нет":
		return false, true
	}
	return false, false
}

func (r *Rule) fail(format string, a ...any) {
	if r.Err == "" {
		r.Err = fmt.Sprintf(format, a...)
	}
}

func (r *Rule) setOption(k, v string, cfg *Config) {
	switch k {
	case "mode":
		v = strings.ToLower(v)
		if v != "twoway" && v != "oneway" && v != "backup" {
			r.fail("mode=%q: допустимо twoway, oneway или backup", v)
			return
		}
		r.Mode = v
	case "master":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			r.fail("master=%q: нужен номер пути в правиле, начиная с 1", v)
			return
		}
		r.Master = n - 1
	case "conflict":
		v = strings.ToLower(v)
		if v != "auto" && v != "ask" {
			r.fail("conflict=%q: допустимо auto или ask", v)
			return
		}
		r.Conflict = v
	case "notify", "recursive", "enabled", "deleteextra", "marker", "watch":
		b, ok := parseBool(v)
		if !ok {
			r.fail("%s=%q: нужно 1/0", k, v)
			return
		}
		switch k {
		case "notify":
			r.Notify = b
		case "recursive":
			r.Recursive = b
		case "enabled":
			r.Enabled = b
		case "deleteextra":
			r.DeleteExtra = b
		case "marker":
			r.Marker = b
		case "watch":
			r.Watch = b
		}
	case "keepmax":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 1000000 {
			r.fail("keepmax=%q: нужно число версий >= 0 (0 — без ограничения)", v)
			return
		}
		r.KeepMax = n
	case "keepage", "archiveafter":
		d, err := parseAge(v)
		if err != nil {
			r.fail("%s=%q: %v", k, v, err)
			return
		}
		if k == "keepage" {
			r.KeepAge = d
		} else {
			r.ArchiveAfter = d
		}
	case "retention":
		v = strings.ToLower(v)
		if v != "or" && v != "and" {
			r.fail("retention=%q: допустимо or или and", v)
			return
		}
		r.Retention = v
	case "archive":
		v = strings.ToLower(v)
		if v != "none" && v != "zip" {
			r.fail("archive=%q: допустимо none или zip", v)
			return
		}
		r.Archive = v
	case "deleted":
		v = strings.ToLower(v)
		if v != "keep" && v != "version" {
			r.fail("deleted=%q: допустимо keep или version", v)
			return
		}
		r.Deleted = v
	case "sourcesubdirs":
		v = strings.ToLower(v)
		if v != "auto" && v != "always" && v != "never" {
			r.fail("sourcesubdirs=%q: допустимо auto, always или never", v)
			return
		}
		r.SubDirs = v
	case "nomarker", "remote", "cloud", "source":
		set := map[int]bool{}
		for _, p := range strings.FieldsFunc(v, func(c rune) bool { return c == ',' || c == ';' || c == ' ' }) {
			n, err := strconv.Atoi(p)
			if err != nil || n < 1 {
				r.fail("%s=%q: нужны номера путей правила, начиная с 1 (например 2,3)", k, v)
				return
			}
			set[n-1] = true
		}
		switch k {
		case "nomarker":
			r.NoMarker = set
		case "remote":
			r.Remote = set
		case "cloud":
			r.Cloud = set
		case "source":
			r.Source = set
		}
	case "mtimetol":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 3600 {
			r.fail("mtimetol=%q: нужно число секунд 0..3600", v)
			return
		}
		r.MtimeTol = n
	case "timeout":
		n, err := strconv.Atoi(v)
		if err != nil || n < 10 || n > 86400 {
			r.fail("timeout=%q: нужно число секунд 10..86400", v)
			return
		}
		r.Timeout = n
	case "trash":
		if v != "folder" && v != "work" && !pathLineRe.MatchString(v) {
			r.fail("trash=%q: допустимо folder, work или полный путь", v)
			return
		}
		r.TrashPlace = v
	case "temp":
		v = strings.ToLower(v)
		if v != "prefix" && v != "work" {
			r.fail("temp=%q: допустимо prefix или work", v)
			return
		}
		r.TempMode = v
	case "directbelow":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			r.fail("directbelow=%q: нужно число КБ >= 0 (0 — всегда через временный файл)", v)
			return
		}
		r.DirectKB = n
	case "description", "desc":
		r.Desc = v
	case "debounce":
		n, err := strconv.Atoi(v)
		if err != nil || n < 100 || n > 60000 {
			r.fail("debounce=%q: нужно число миллисекунд 100..60000", v)
			return
		}
		r.Debounce = n
	case "ignore":
		for _, p := range strings.Split(v, ";") {
			if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
				r.Ignore = append(r.Ignore, p)
			}
		}
	case "trashdays":
		if v == "" {
			r.TrashDays = -1
			return
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			r.fail("TrashDays=%q: нужно число >= 0 или пусто", v)
			return
		}
		r.TrashDays = n
	case "scan":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			r.fail("scan=%q: нужно число секунд >= 0", v)
			return
		}
		r.Scan, r.ScanSet = n, true
	case "maxdeletepercent":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			r.fail("MaxDeletePercent=%q: нужно 1..100", v)
			return
		}
		r.MaxDeletePct = n
	default:
		cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("[%s] неизвестная опция %q", r.Name, k))
	}
}

func ParseConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfigText(string(data))
}

// ParseConfigText разбирает текст конфигурации (см. ParseConfig).
func ParseConfigText(text string) (*Config, error) {
	text = strings.TrimPrefix(text, "\ufeff")
	cfg := &Config{Settings: map[string]string{}}
	var cur *Rule
	var conn *Connection
	inSettings := false
	started := false // встретилась ли первая секция или строка настройки
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	ln := 0
	warn := func(f string, a ...any) {
		cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("строка %d: ", ln)+fmt.Sprintf(f, a...))
	}
	for sc.Scan() {
		ln++
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == ';' || line[0] == '#' {
			if !started && line != "" {
				cfg.Header = append(cfg.Header, line)
			}
			continue
		}
		started = true
		if line[0] == '[' && line[len(line)-1] == ']' {
			name := strings.TrimSpace(line[1 : len(line)-1])
			conn = nil
			if strings.EqualFold(name, "settings") {
				inSettings, cur = true, nil
				continue
			}
			inSettings = false
			if len(name) > 11 && strings.EqualFold(name[:11], "connection ") {
				cur = nil
				conn = &Connection{Name: strings.TrimSpace(name[11:]), Port: 22}
				cfg.Conns = append(cfg.Conns, conn)
				continue
			}
			cur = newRule(name)
			cfg.Rules = append(cfg.Rules, cur)
			continue
		}
		if pathLineRe.MatchString(line) {
			if conn != nil {
				warn("путь внутри подключения: %s", line)
				continue
			}
			if cur == nil {
				warn("путь вне правила: %s", line)
				continue
			}
			cur.Endpoints = append(cur.Endpoints, &Endpoint{Raw: line})
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			warn("непонятная строка: %s", line)
			continue
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if inSettings {
			if _, dup := cfg.Settings[k]; !dup {
				cfg.SettingsOrder = append(cfg.SettingsOrder, k)
			}
			cfg.Settings[k] = v
			continue
		}
		if conn != nil {
			conn.set(k, v)
			continue
		}
		if cur == nil {
			warn("опция вне правила: %s", line)
			continue
		}
		if k != "description" && k != "desc" {
			cur.record(k, v)
		}
		cur.setOption(k, v, cfg)
	}
	cfg.applyDefaults()
	for _, r := range cfg.Rules {
		if r.Mode == "backup" && len(r.Source) == 0 {
			r.Source[0] = true
		}
		if !r.ScanSet {
			// Облако и сетевые диски не присылают событий о чужих изменениях, а сканирование по сети дорогое.
			switch {
			case len(r.Cloud) > 0:
				r.Scan = 600
			case len(r.Remote) > 0:
				r.Scan = 120
			case r.Watch: // при наблюдателе полное сканирование нужно лишь как страховка
				r.Scan = 900
			default:
				r.Scan = 60
			}
		}
	}
	return cfg, sc.Err()
}

// prepare определяет по диску: папки / маски / отдельные файлы. Вызывается перед каждым проходом.
func (r *Rule) prepare() {
	if r.Mode == "backup" {
		r.prepareBackup()
		return
	}
	var masks []string
	for _, e := range r.Endpoints {
		e.parse()
		if e.Mask != "" {
			masks = append(masks, strings.ToLower(e.Mask))
		}
	}
	sort.Strings(masks)
	r.Masks = r.Masks[:0]
	for i, m := range masks {
		if i == 0 || m != masks[i-1] {
			r.Masks = append(r.Masks, m)
		}
	}
	r.FileMode = false
	if len(r.Masks) > 0 {
		return
	}
	files, dirs := 0, 0
	for _, e := range r.Endpoints {
		if fi, err := statEP(e); err == nil {
			if fi.IsDir() {
				dirs++
			} else {
				files++
			}
		}
	}
	if files > 0 && dirs > 0 {
		r.fail("в одном правиле смешаны файлы и папки (без маски так нельзя)")
		return
	}
	if files > 0 {
		r.FileMode = true
		for _, e := range r.Endpoints {
			e.splitFile()
		}
	}
}

func lowerClean(p string) string { return strings.ToLower(filepath.Clean(p)) }

func under(child, parent string) bool {
	sep := string(filepath.Separator)
	if strings.HasPrefix(child, "sftp://") {
		sep = "/"
	}
	return strings.HasPrefix(child+sep, parent+sep)
}

func fullPath(e *Endpoint) string {
	if e.Conn != "" {
		p := e.Dir
		if e.File != "" {
			p = path.Join(p, e.File)
		}
		return "sftp://" + strings.ToLower(e.Conn) + path.Clean(p)
	}
	if e.File != "" {
		return lowerClean(filepath.Join(e.Dir, e.File))
	}
	return lowerClean(e.Dir)
}

func epOverlap(a, b *Endpoint) bool {
	if (a.Conn == "") != (b.Conn == "") || !strings.EqualFold(a.Conn, b.Conn) {
		return false
	}
	pa, pb := fullPath(a), fullPath(b)
	return under(pa, pb) || under(pb, pa)
}

func disjointMasks(a, b *Rule) bool {
	if len(a.Masks) == 0 || len(b.Masks) == 0 {
		return false
	}
	for _, x := range a.Masks {
		for _, y := range b.Masks {
			if x == y {
				return false
			}
		}
	}
	return true
}

// Validate проверяет правила: минимум 2 пути, пересечения, дубликаты имён.
// Некорректные правила получают Err и не запускаются; остальные работают.
func (c *Config) Validate() {
	cseen := map[string]bool{}
	for _, cn := range c.Conns {
		cn.finish()
		if k := strings.ToLower(cn.Name); cseen[k] {
			cn.fail("повторяющееся имя подключения")
		} else {
			cseen[k] = true
		}
	}
	seen := map[string]bool{}
	for _, r := range c.Rules {
		key := strings.ToLower(r.Name)
		if seen[key] {
			r.fail("повторяющееся имя правила")
		}
		seen[key] = true
		if len(r.Endpoints) < 2 {
			r.fail("нужно минимум 2 пути")
		}
		if r.Mode == "backup" {
			if len(r.Endpoints) >= 2 && len(r.Source) >= len(r.Endpoints) {
				r.fail("в режиме backup нужен хотя бы один резервный путь: не все пути могут быть источниками")
			}
			for i := range r.Source {
				if i >= len(r.Endpoints) {
					r.fail("source: пути №%d нет в правиле", i+1)
				}
			}
		}
		if r.Mode == "oneway" && r.Master >= len(r.Endpoints) {
			r.fail("master=%d, но путей только %d", r.Master+1, len(r.Endpoints))
		}
		r.checkWorkPlaces(c)
		for _, e := range r.Endpoints {
			e.parse()
			if e.Conn == "" {
				continue
			}
			if cn := c.ConnByName(e.Conn); cn == nil {
				r.fail("подключение %q не найдено (раздел [Connection %s])", e.Conn, e.Conn)
			} else if cn.Err != "" {
				r.fail("подключение %q с ошибкой: %s", e.Conn, cn.Err)
			}
		}
		for i := range r.NoMarker {
			if i >= len(r.Endpoints) {
				r.fail("nomarker: пути №%d нет в правиле", i+1)
			}
		}
		for i := range r.Remote {
			if i >= len(r.Endpoints) {
				r.fail("remote: пути №%d нет в правиле", i+1)
			}
			if r.Cloud[i] {
				r.fail("путь №%d указан и в remote, и в cloud", i+1)
			}
		}
		for i := range r.Cloud {
			if i >= len(r.Endpoints) {
				r.fail("cloud: пути №%d нет в правиле", i+1)
			}
		}
		if r.Scan == 0 && (len(r.Remote) > 0 || len(r.Cloud) > 0) {
			c.Warnings = append(c.Warnings, fmt.Sprintf("[%s] scan=0 при сетевых путях: изменения на удалённой стороне не будут обнаруживаться", r.Name))
		}
		r.prepare()
	}
	for i, ra := range c.Rules {
		if !ra.Enabled || ra.Err != "" {
			continue
		}
		for ia, ea := range ra.Endpoints {
			for ib := ia + 1; ib < len(ra.Endpoints); ib++ {
				if epOverlap(ea, ra.Endpoints[ib]) {
					ra.fail("пути %d и %d совпадают или вложены друг в друга", ia+1, ib+1)
				}
			}
		}
		for _, rb := range c.Rules[i+1:] {
			if !rb.Enabled || rb.Err != "" || ra.Err != "" {
				continue
			}
			for _, ea := range ra.Endpoints {
				for _, eb := range rb.Endpoints {
					if !epOverlap(ea, eb) {
						continue
					}
					if disjointMasks(ra, rb) {
						c.Warnings = append(c.Warnings, fmt.Sprintf("правила [%s] и [%s] работают в одной папке, но с разными масками", ra.Name, rb.Name))
						continue
					}
					rb.fail("пересекается с правилом [%s] (%s)", ra.Name, ea.Raw)
				}
			}
		}
	}
}

func safeName(name string) string {
	s := regexp.MustCompile(`[^\p{L}\p{N}_-]+`).ReplaceAllString(name, "_")
	return fmt.Sprintf("%s-%08x", s, crc32.ChecksumIEEE([]byte(strings.ToLower(name))))
}

// applyDefaults подставляет значения из [Settings] и встроенные умолчания.
func (c *Config) applyDefaults() {
	if wd := c.Settings["workdir"]; wd != "" {
		c.WorkDir = wd
	} else {
		exe, _ := os.Executable()
		c.WorkDir = filepath.Join(filepath.Dir(exe), "work")
	}
	gTrash, gTemp, gDirect := "folder", "prefix", 1024
	if v := c.Settings["trash"]; v != "" {
		if v == "folder" || v == "work" || pathLineRe.MatchString(v) {
			gTrash = v
		} else {
			c.Warnings = append(c.Warnings, fmt.Sprintf("[Settings] trash=%q не понят, использую folder", v))
		}
	}
	if v := strings.ToLower(c.Settings["temp"]); v != "" {
		if v == "prefix" || v == "work" {
			gTemp = v
		} else {
			c.Warnings = append(c.Warnings, fmt.Sprintf("[Settings] temp=%q не понят, использую prefix", v))
		}
	}
	if v := c.Settings["directbelow"]; v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			gDirect = n
		} else {
			c.Warnings = append(c.Warnings, fmt.Sprintf("[Settings] directbelow=%q не понят, использую %d", v, gDirect))
		}
	}
	for _, r := range c.Rules {
		r.workDir = c.WorkDir
		if r.TrashPlace == "" {
			r.TrashPlace = gTrash
		}
		if r.TempMode == "" {
			r.TempMode = gTemp
		}
		if r.DirectKB < 0 {
			r.DirectKB = gDirect
		}
	}
}

// trashRoot — файловая система и папка корзины для пути №i (с 0).
func (r *Rule) trashRoot(i int) (FileFS, string) {
	e := r.Endpoints[i]
	switch r.TrashPlace {
	case "folder", "":
		return e.FS, e.FS.Join(e.Dir, trashDir)
	case "work":
		return theLocalFS, filepath.Join(r.workDir, "trash", safeName(r.Name), fmt.Sprintf("ep%d", i+1))
	}
	return theLocalFS, filepath.Join(r.TrashPlace, safeName(r.Name), fmt.Sprintf("ep%d", i+1))
}

// checkWorkPlaces: корзина/временные файлы вне папок не должны попадать внутрь синхронизируемых путей.
func (r *Rule) checkWorkPlaces(c *Config) {
	var roots []string
	if r.TrashPlace != "folder" && r.TrashPlace != "" {
		if r.TrashPlace == "work" {
			roots = append(roots, r.workDir)
		} else {
			roots = append(roots, r.TrashPlace)
		}
	}
	if r.TempMode == "work" {
		roots = append(roots, r.workDir)
	}
	for _, root := range roots {
		lr := lowerClean(root)
		for _, other := range c.Rules {
			for _, e := range other.Endpoints {
				if len(e.Raw) >= 7 && strings.EqualFold(e.Raw[:7], "sftp://") {
					continue
				}
				ep := lowerClean(filepath.Dir(e.Raw))
				if !strings.ContainsAny(filepath.Base(e.Raw), "*?") {
					ep = lowerClean(e.Raw)
				}
				if under(lr, ep) {
					r.fail("рабочая папка %s находится внутри синхронизируемого пути %s — задайте другой WorkDir или trash", root, e.Raw)
					return
				}
			}
		}
	}
}

func (r *Rule) useMarker(i int) bool {
	if r.Mode == "backup" && r.Source[i] {
		return false // источник резерва никогда не изменяется
	}
	return r.Marker && !r.NoMarker[i]
}

func (r *Rule) isSource(i int) bool { return r.Mode == "backup" && r.Source[i] }

// prepareBackup разбирает пути режима backup: источники — папки, файлы или маски, резервные пути — всегда папки.
func (r *Rule) prepareBackup() {
	r.FileMode = false
	r.Masks = r.Masks[:0]
	for i, e := range r.Endpoints {
		e.parse()
		if !r.Source[i] || e.Mask != "" {
			continue
		}
		if fi, err := statEP(e); err == nil && !fi.IsDir() {
			e.splitFile()
		}
	}
}

// masksFor — маски файлов для пути: в режиме backup у каждого источника своя.
func (r *Rule) masksFor(e *Endpoint) []string {
	if r.Mode == "backup" {
		if e.Mask != "" {
			return []string{strings.ToLower(e.Mask)}
		}
		return nil
	}
	return r.Masks
}

var ageRe = regexp.MustCompile(`^(\d+)\s*(min|m|h|d|w|mo|mon|y)$`)

// parseAge разбирает возраст: 90min (или 90m) — минуты, 12h — часы, 30d — дни, 2w — недели, 6mo — месяцы (30 дней), 1y — год.
func parseAge(v string) (time.Duration, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || v == "0" {
		return 0, nil
	}
	m := ageRe.FindStringSubmatch(v)
	if m == nil {
		return 0, fmt.Errorf("нужен возраст вида 90min, 12h, 30d, 2w, 6mo или 1y")
	}
	n, _ := strconv.Atoi(m[1])
	var unit time.Duration
	switch m[2] {
	case "min", "m":
		unit = time.Minute
	case "h":
		unit = time.Hour
	case "d":
		unit = 24 * time.Hour
	case "w":
		unit = 7 * 24 * time.Hour
	case "mo", "mon":
		unit = 30 * 24 * time.Hour
	case "y":
		unit = 365 * 24 * time.Hour
	}
	return time.Duration(n) * unit, nil
}

// sig — отпечаток настроек правила: по нему при перечитывании конфига
// понимаем, какие правила изменились и требуют перезапуска.
func (r *Rule) sig() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s|%s|%d|%s|%t|%q|%d|%d|%t|%d|%t|%t|%t|%v|%d", r.Name, r.Mode, r.Master, r.Conflict,
		r.Notify, r.Ignore, r.TrashDays, r.Scan, r.Recursive, r.MaxDeletePct, r.DeleteExtra,
		r.Marker, r.Watch, r.NoMarker, r.Debounce)
	fmt.Fprintf(&sb, "|%v|%d|%v|%s|%s|%v|%s|%s", r.Source, r.KeepMax, r.KeepAge, r.Retention, r.Archive, r.ArchiveAfter, r.Deleted, r.SubDirs)
	fmt.Fprintf(&sb, "|%v|%v|%d|%d", r.Remote, r.Cloud, r.MtimeTol, r.Timeout)
	fmt.Fprintf(&sb, "|%s|%s|%d|%s", r.TrashPlace, r.TempMode, r.DirectKB, r.workDir)
	for _, e := range r.Endpoints {
		sb.WriteString("|" + e.Raw)
	}
	return sb.String()
}

// record запоминает явно заданную опцию (для сохранения конфига из веб-интерфейса).
func (r *Rule) record(k, v string) {
	for i := range r.Explicit {
		if r.Explicit[i].K == k {
			r.Explicit[i].V = v
			return
		}
	}
	r.Explicit = append(r.Explicit, KV{k, v})
}

var canonKeys = map[string]string{
	"trashdays": "TrashDays", "mtimetol": "MtimeTol", "timeout": "Timeout", "remote": "Remote", "cloud": "Cloud", "maxdeletepercent": "MaxDeletePercent", "deleteextra": "DeleteExtra",
	"directbelow": "DirectBelow", "nomarker": "NoMarker", "trayclick": "TrayClick",
	"traydoubleclick": "TrayDoubleClick", "trayblinkms": "TrayBlinkMs", "workdir": "WorkDir", "logfile": "LogFile",
	"statedir": "StateDir", "webui": "WebUI", "webportopen": "WebPortOpen", "webportauth": "WebPortAuth",
	"webopenbind": "WebOpenBind", "webauthbind": "WebAuthBind", "webhosts": "WebHosts",
	"notifications": "Notifications", "trash": "Trash", "temp": "Temp",
}

func canonKey(k string) string {
	if c, ok := canonKeys[k]; ok {
		return c
	}
	return k
}

// Render записывает конфигурацию обратно в текст ini (комментарии внутри правил не сохраняются).
func (c *Config) Render() string {
	var b strings.Builder
	for _, h := range c.Header {
		b.WriteString(h + "\n")
	}
	if len(c.Header) > 0 {
		b.WriteString("\n")
	}
	if len(c.SettingsOrder) > 0 {
		b.WriteString("[Settings]\n")
		for _, k := range c.SettingsOrder {
			fmt.Fprintf(&b, "%s=%s\n", canonKey(k), c.Settings[k])
		}
		b.WriteString("\n")
	}
	for _, cn := range c.Conns {
		fmt.Fprintf(&b, "[Connection %s]\n", cn.Name)
		if cn.Desc != "" {
			fmt.Fprintf(&b, "description=%s\n", cn.Desc)
		}
		for _, kv := range cn.Explicit {
			fmt.Fprintf(&b, "%s=%s\n", kv.K, kv.V)
		}
		b.WriteString("\n")
	}
	for _, r := range c.Rules {
		fmt.Fprintf(&b, "[%s]\n", r.Name)
		if r.Desc != "" {
			fmt.Fprintf(&b, "description=%s\n", r.Desc)
		}
		for _, kv := range r.Explicit {
			fmt.Fprintf(&b, "%s=%s\n", canonKey(kv.K), kv.V)
		}
		for _, e := range r.Endpoints {
			b.WriteString(e.Raw + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// kind — тип пути №i: local, remote (сетевой диск) или cloud (облако через rclone mount).
func (r *Rule) kind(i int) string {
	if i < len(r.Endpoints) && (r.Endpoints[i].Conn != "" || (len(r.Endpoints[i].Raw) >= 7 && strings.EqualFold(r.Endpoints[i].Raw[:7], "sftp://"))) {
		return "remote"
	}
	switch {
	case r.Cloud[i]:
		return "cloud"
	case r.Remote[i]:
		return "remote"
	}
	return "local"
}

// mtimeReliable: можно ли доверять времени изменения на этом пути (у облака оно часто не сохраняется).
func (r *Rule) mtimeReliable(i int) bool { return !r.Cloud[i] }

// tol — допуск сравнения времени изменения в наносекундах.
func (r *Rule) tol() int64 { return int64(time.Duration(r.MtimeTol) * time.Second) }

// stall — сколько ждать ответа от пути (0 — не контролировать, это локальный диск).
func (r *Rule) stall(i int) time.Duration {
	if r.kind(i) == "local" {
		return 0
	}
	if r.Timeout > 0 {
		return time.Duration(r.Timeout) * time.Second
	}
	if r.Cloud[i] {
		return 180 * time.Second
	}
	return 60 * time.Second
}

// op выполняет операцию над путём №i; для удалённых путей — с ограничением времени ожидания.
func (r *Rule) op(i int, fn func() error) error {
	if d := r.stall(i); d > 0 {
		return guardOp(d, fn)
	}
	return fn()
}

func (c *Connection) fail(format string, a ...any) {
	if c.Err == "" {
		c.Err = fmt.Sprintf(format, a...)
	}
}

func (c *Connection) record(k, v string) {
	for i := range c.Explicit {
		if c.Explicit[i].K == k {
			c.Explicit[i].V = v
			return
		}
	}
	c.Explicit = append(c.Explicit, KV{k, v})
}

func (c *Connection) set(k, v string) {
	if k != "description" && k != "desc" {
		c.record(k, v)
	}
	switch k {
	case "description", "desc":
		c.Desc = v
	case "host":
		c.Host = v
	case "port":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			c.fail("port=%q: нужен порт 1..65535", v)
			return
		}
		c.Port = n
	case "user":
		c.User = v
	case "auth":
		v = strings.ToLower(v)
		if v != "key" && v != "password" {
			c.fail("auth=%q: допустимо key или password", v)
			return
		}
		c.Auth = v
	case "keyfile":
		c.KeyFile = v
	case "hostkey":
		c.HostKey = v
	default:
		c.fail("неизвестная опция %q", k)
	}
}

// finish проверяет подключение после разбора файла.
func (c *Connection) finish() {
	if c.Auth == "" {
		c.Auth = "password"
		if c.KeyFile != "" {
			c.Auth = "key"
		}
	}
	if c.Host == "" {
		c.fail("не указан host")
	}
	if c.User == "" {
		c.fail("не указан user")
	}
	if c.Auth == "key" && c.KeyFile == "" {
		c.fail("auth=key, но не указан keyfile")
	}
	if strings.ContainsAny(c.Name, "/\\") || c.Name == "" {
		c.fail("недопустимое имя подключения")
	}
}

// ConnByName возвращает подключение по имени (без учёта регистра).
func (c *Config) ConnByName(name string) *Connection {
	for _, x := range c.Conns {
		if strings.EqualFold(x.Name, name) {
			return x
		}
	}
	return nil
}
