package main

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func stampOf(t *testing.T, p string) string {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.ModTime().Format(verStampLayout)
}

func versionsIn(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, n := range listNamesAll(t, dir) {
		if _, ok := parseVersionName(dir, n); ok {
			out = append(out, n)
		}
	}
	return out
}

func listNamesAll(t *testing.T, dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func TestBackupVersions(t *testing.T) {
	en, cfg := setup(t, "[B]\nmode=backup\nscan=0\nwatch=0\n{R}/src\n{R}/t1\n{R}/t2\n")
	r := cfg.Rules[0]
	src, t1, t2 := r.Endpoints[0].Raw, r.Endpoints[1].Raw, r.Endpoints[2].Raw
	srcFile := filepath.Join(src, "File Name.ext")
	wr(t, srcFile, "v1", 5*time.Hour)
	wr(t, filepath.Join(src, "sub", "b.txt"), "b", 5*time.Hour)
	v1 := stampOf(t, srcFile)
	if !en.RunOnce() {
		t.Fatalf("ошибка прохода: %+v", en.Events())
	}
	for _, d := range []string{t1, t2} {
		if rd(t, filepath.Join(d, "File Name.ext")) != "v1" || rd(t, filepath.Join(d, "sub", "b.txt")) != "b" {
			t.Fatalf("файлы не скопированы в %s", d)
		}
		if len(versionsIn(t, d)) != 0 {
			t.Fatal("у нового файла версий быть не должно")
		}
	}
	if len(markers(src)) != 0 || len(listNamesAll(t, src)) != 2 {
		t.Fatalf("источник не должен изменяться: %v", listNamesAll(t, src))
	}
	// файл изменился: старое остаётся версией с датой его изменения, новый — под настоящим именем
	wr(t, srcFile, "v2-longer", 3*time.Hour)
	v2 := stampOf(t, srcFile)
	en.RunOnce()
	for _, d := range []string{t1, t2} {
		if rd(t, filepath.Join(d, "File Name.ext")) != "v2-longer" {
			t.Fatal("актуальная версия не обновилась")
		}
		ver := filepath.Join(d, "File Name [ver-"+v1+"].ext")
		if rd(t, ver) != "v1" {
			t.Fatalf("версия %s не найдена: %v", ver, listNamesAll(t, d))
		}
	}
	// третья версия
	wr(t, srcFile, "v3", 1*time.Hour)
	en.RunOnce()
	vs := versionsIn(t, t1)
	if len(vs) != 2 || rd(t, filepath.Join(t1, "File Name [ver-"+v2+"].ext")) != "v2-longer" {
		t.Fatalf("версии: %v", vs)
	}
	// повторный проход ничего не меняет
	c0, _ := readCounters(en, r)
	en.RunOnce()
	if c1, _ := readCounters(en, r); c1 != c0 {
		t.Fatal("без изменений копирования быть не должно")
	}
	// удаление в источнике: по умолчанию резерв остаётся как есть
	os.Remove(srcFile)
	en.RunOnce()
	if rd(t, filepath.Join(t1, "File Name.ext")) != "v3" {
		t.Fatal("по умолчанию удаление источника резерв не затрагивает")
	}
}

func TestBackupRetentionKeepMax(t *testing.T) {
	en, cfg := setup(t, "[B]\nmode=backup\nscan=0\nwatch=0\nkeepmax=2\n{R}/src\n{R}/t\n")
	r := cfg.Rules[0]
	src, tg := r.Endpoints[0].Raw, r.Endpoints[1].Raw
	f := filepath.Join(src, "a.txt")
	for i, age := range []time.Duration{9 * time.Hour, 7 * time.Hour, 5 * time.Hour, 3 * time.Hour, time.Hour} {
		wr(t, f, strings.Repeat("x", i+1), age)
		en.RunOnce()
	}
	vs := versionsIn(t, tg)
	if len(vs) != 2 {
		t.Fatalf("должно остаться 2 версии: %v", vs)
	}
	if rd(t, filepath.Join(tg, "a.txt")) != "xxxxx" {
		t.Fatal("актуальный файл не должен удаляться")
	}
	for _, v := range vs {
		if c := rd(t, filepath.Join(tg, v)); c != "xxxx" && c != "xxx" {
			t.Fatalf("осталась не самая новая версия: %s=%q", v, c)
		}
	}
}

func TestRetentionLogic(t *testing.T) {
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.Local)
	mk := func(hoursAgo ...int) []verInfo {
		var v []verInfo
		for _, h := range hoursAgo {
			v = append(v, verInfo{name: "v", stamp: now.Add(-time.Duration(h) * time.Hour)})
		}
		return v
	}
	count := func(d []verInfo) int { return len(d) }
	vers := mk(1, 5, 30, 60, 100) // от новых к старым
	if n := count(retentionDelete(vers, now, 0, 0, "or")); n != 0 {
		t.Fatalf("без ограничений ничего не удаляется: %d", n)
	}
	if n := count(retentionDelete(vers, now, 3, 0, "or")); n != 2 {
		t.Fatalf("по количеству: %d", n)
	}
	if n := count(retentionDelete(vers, now, 0, 24*time.Hour, "or")); n != 3 {
		t.Fatalf("по возрасту: %d", n)
	}
	if n := count(retentionDelete(vers, now, 4, 24*time.Hour, "or")); n != 3 {
		t.Fatalf("ИЛИ (старше суток либо сверх 4): %d", n)
	}
	if n := count(retentionDelete(vers, now, 4, 24*time.Hour, "and")); n != 1 {
		t.Fatalf("И (старше суток и сверх 4): %d", n)
	}
	if n := count(retentionDelete(vers, now, 2, 80*time.Hour, "and")); n != 1 {
		t.Fatalf("И: %d", n)
	}
	shuffled := []verInfo{vers[3], vers[0], vers[4], vers[2], vers[1]}
	if n := count(retentionDelete(shuffled, now, 2, 0, "or")); n != 3 {
		t.Fatalf("порядок: %d", n)
	}
	for in, want := range map[string]time.Duration{"90min": 90 * time.Minute, "90m": 90 * time.Minute, "12h": 12 * time.Hour, "30d": 30 * 24 * time.Hour,
		"2w": 14 * 24 * time.Hour, "6mo": 180 * 24 * time.Hour, "1y": 365 * 24 * time.Hour, "": 0, "0": 0} {
		if got, err := parseAge(in); err != nil || got != want {
			t.Errorf("parseAge(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := parseAge("месяц"); err == nil {
		t.Fatal("мусор должен давать ошибку")
	}
	if v, ok := parseVersionName("d", "File Name [ver-2026-10-30 14-05-09].ext"); !ok || v.stamp.Format(verStampLayout) != "2026-10-30 14-05-09" || v.group != "d\x00File Name.ext" {
		t.Fatalf("разбор имени версии: %+v %v", v, ok)
	}
	if v, ok := parseVersionName("d", "File Name [ver-2026-10-30 14-05-09-2].ext.zip"); !ok || !v.archived || v.group != "d\x00File Name.ext" {
		t.Fatalf("разбор архива: %+v %v", v, ok)
	}
	if _, ok := parseVersionName("d", "обычный файл.txt"); ok {
		t.Fatal("обычный файл не версия")
	}
}

func TestBackupZipArchive(t *testing.T) {
	en, cfg := setup(t, "[B]\nmode=backup\nscan=0\nwatch=0\narchive=zip\n{R}/src\n{R}/t\n")
	r := cfg.Rules[0]
	src, tg := r.Endpoints[0].Raw, r.Endpoints[1].Raw
	f := filepath.Join(src, "doc.txt")
	wr(t, f, "first version text", 4*time.Hour)
	stamp := stampOf(t, f)
	en.RunOnce()
	wr(t, f, "second", 2*time.Hour)
	en.RunOnce()
	zp := filepath.Join(tg, "doc [ver-"+stamp+"].txt.zip")
	zr, err := zip.OpenReader(zp)
	if err != nil {
		t.Fatalf("архив версии: %v (%v)", err, listNamesAll(t, tg))
	}
	defer zr.Close()
	if len(zr.File) != 1 || zr.File[0].Name != "doc.txt" {
		t.Fatalf("внутри архива: %+v", zr.File)
	}
	rc, _ := zr.File[0].Open()
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "first version text" {
		t.Fatalf("содержимое архива: %q", b)
	}
	if exists(filepath.Join(tg, "doc [ver-"+stamp+"].txt")) {
		t.Fatal("несжатая версия должна быть удалена")
	}
	if rd(t, filepath.Join(tg, "doc.txt")) != "second" {
		t.Fatal("актуальный файл не сжимается")
	}
}

func TestBackupDeletedAsVersionAndAdoption(t *testing.T) {
	en, cfg := setup(t, "[B]\nmode=backup\nscan=0\nwatch=0\ndeleted=version\n{R}/src\n{R}/t\n")
	r := cfg.Rules[0]
	src, tg := r.Endpoints[0].Raw, r.Endpoints[1].Raw
	same := filepath.Join(src, "same.txt")
	wr(t, same, "equal", 3*time.Hour)
	wr(t, filepath.Join(tg, "same.txt"), "equal", 3*time.Hour)
	fi, _ := os.Stat(same)
	os.Chtimes(filepath.Join(tg, "same.txt"), fi.ModTime(), fi.ModTime())
	wr(t, filepath.Join(src, "diff.txt"), "new", 2*time.Hour)
	wr(t, filepath.Join(tg, "diff.txt"), "old-content", 8*time.Hour)
	oldStamp := stampOf(t, filepath.Join(tg, "diff.txt"))
	en.RunOnce()
	if len(versionsIn(t, tg)) != 1 || rd(t, filepath.Join(tg, "diff [ver-"+oldStamp+"].txt")) != "old-content" || rd(t, filepath.Join(tg, "diff.txt")) != "new" {
		t.Fatalf("усыновление/версия: %v", listNamesAll(t, tg))
	}
	if rd(t, filepath.Join(tg, "same.txt")) != "equal" {
		t.Fatal("одинаковый файл не должен меняться")
	}
	os.Remove(filepath.Join(src, "same.txt"))
	en.RunOnce()
	if exists(filepath.Join(tg, "same.txt")) || len(versionsIn(t, tg)) != 2 {
		t.Fatalf("после удаления источника: %v", listNamesAll(t, tg))
	}
}

func TestBackupMultipleSourcesAndMasks(t *testing.T) {
	en, cfg := setup(t, "[B]\nmode=backup\nsource=1,2,3\nscan=0\nwatch=0\n{R}/docs\n{R}/photos\n{R}/misc/*.pdf\n{R}/t\n")
	r := cfg.Rules[0]
	root := filepath.Dir(r.Endpoints[0].Raw)
	wr(t, filepath.Join(root, "docs", "a.txt"), "a", time.Hour)
	wr(t, filepath.Join(root, "photos", "p.jpg"), "p", time.Hour)
	wr(t, filepath.Join(root, "misc", "one.pdf"), "pdf", time.Hour)
	wr(t, filepath.Join(root, "misc", "two.txt"), "txt", time.Hour)
	if !en.RunOnce() {
		t.Fatalf("ошибка: %+v", en.Events())
	}
	tg := r.Endpoints[3].Raw
	if rd(t, filepath.Join(tg, "docs", "a.txt")) != "a" || rd(t, filepath.Join(tg, "photos", "p.jpg")) != "p" {
		t.Fatalf("папки-источники должны лежать в подпапках: %v", listNamesAll(t, tg))
	}
	if rd(t, filepath.Join(tg, "one.pdf")) != "pdf" || exists(filepath.Join(tg, "two.txt")) {
		t.Fatal("маска-источник копирует только подходящие файлы прямо в корень")
	}
}

func TestBackupSingleFileSourceAndEvents(t *testing.T) {
	en, cfg := setup(t, "[B]\nmode=backup\nscan=0\nwatch=0\n{R}/conf/settings.ini\n{R}/t\n")
	r := cfg.Rules[0]
	root := filepath.Dir(filepath.Dir(r.Endpoints[0].Raw))
	f := filepath.Join(root, "conf", "settings.ini")
	wr(t, f, "v1", time.Hour)
	en.RunOnce()
	tg := r.Endpoints[1].Raw
	if rd(t, filepath.Join(tg, "settings.ini")) != "v1" || r.Endpoints[0].IsFile != true {
		t.Fatalf("файл-источник: %v %+v", listNamesAll(t, tg), r.Endpoints[0])
	}
	wr(t, f, "v2 longer", 30*time.Second)
	rt := en.rtFor(r)
	if _, err := en.pass(r, rt, false, []rawEv{{0, "settings.ini"}}, true); err != nil {
		t.Fatal(err)
	}
	if rd(t, filepath.Join(tg, "settings.ini")) != "v2 longer" || len(versionsIn(t, tg)) != 1 {
		t.Fatalf("после события: %v", listNamesAll(t, tg))
	}
}

func TestBackupCloudTargetIgnoresMtime(t *testing.T) {
	en, cfg := setup(t, "[B]\nmode=backup\ncloud=2\nscan=0\nwatch=0\n{R}/src\n{R}/cloud\n")
	r := cfg.Rules[0]
	src, tg := r.Endpoints[0].Raw, r.Endpoints[1].Raw
	wr(t, filepath.Join(src, "x.txt"), "data", time.Hour)
	en.RunOnce()
	c0, _ := readCounters(en, r)
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(filepath.Join(tg, "x.txt"), old, old)
	en.RunOnce()
	if c1, _ := readCounters(en, r); c1 != c0 || len(versionsIn(t, tg)) != 0 {
		t.Fatal("изменение времени в облаке не должно приводить к копированию")
	}
}

func TestBackupConfigValidation(t *testing.T) {
	root := t.TempDir()
	ini := "[A]\nmode=backup\nkeepage=3mo\nkeepmax=5\nretention=and\narchive=zip\narchiveafter=7d\ndeleted=version\nsourcesubdirs=always\n{R}/a\n{R}/b\n[B]\nmode=backup\nsource=3\n{R}/c\n{R}/d\n[C]\nmode=backup\nsource=1,2\n{R}/e\n{R}/f\n[D]\nmode=backup\nkeepage=давно\n{R}/g\n{R}/h\n[E]\nmode=backup\nretention=xor\n{R}/i\n{R}/j\n"
	ini = strings.ReplaceAll(ini, "{R}", filepath.ToSlash(root))
	f := filepath.Join(root, "t.ini")
	os.WriteFile(f, []byte(ini), 0o644)
	cfg, err := loadConfig(f)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Rules[0]
	if a.Err != "" || a.KeepMax != 5 || a.KeepAge != 90*24*time.Hour || a.Retention != "and" || a.Archive != "zip" || a.ArchiveAfter != 7*24*time.Hour || a.Deleted != "version" || !a.Source[0] {
		t.Fatalf("A: %+v", a)
	}
	for i, name := range []string{"B (source вне диапазона)", "C (нет резервного пути)", "D (плохой возраст)", "E (плохая логика)"} {
		if cfg.Rules[i+1].Err == "" {
			t.Errorf("правило %s должно давать ошибку", name)
		}
	}
	if txt := cfg.Render(); !strings.Contains(txt, "keepmax=5") {
		t.Fatalf("Render потерял настройки резерва:\n%s", txt)
	}
}
