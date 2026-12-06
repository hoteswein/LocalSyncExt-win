package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Режим backup («Резерв с версиями»): источники (папки, файлы, маски) копируются в одну или несколько
// резервных папок. Новый файл лежит под своим настоящим именем; когда источник изменился, прежняя версия в
// резерве получает в имени дату изменения: "Имя [ver-ГГГГ-ММ-ДД ЧЧ-мм-сс].расширение".
// Старые версии удаляются по возрасту и/или количеству, при желании сжимаются в zip.

const verStampLayout = "2006-01-02 15-04-05"

var verRe = regexp.MustCompile(`^(.*) \[ver-(\d{4}-\d{2}-\d{2} \d{2}-\d{2}-\d{2})(?:-(\d+))?\](.*)$`)

func versionName(base string, stamp time.Time, n int) string {
	stem, ext := splitName(base)
	s := stamp.Format(verStampLayout)
	if n > 1 {
		s += "-" + strconv.Itoa(n)
	}
	return stem + " [ver-" + s + "]" + ext
}

type verInfo struct {
	name, dir, group string
	stamp            time.Time
	archived         bool
}

// parseVersionName распознаёт файл-версию по имени.
func parseVersionName(dir, name string) (verInfo, bool) {
	if tempNameRe.MatchString(name) {
		return verInfo{}, false
	}
	m := verRe.FindStringSubmatch(name)
	if m == nil {
		return verInfo{}, false
	}
	t, err := time.ParseInLocation(verStampLayout, m[2], time.Local)
	if err != nil {
		return verInfo{}, false
	}
	suffix := m[4]
	archived := strings.HasSuffix(strings.ToLower(suffix), ".zip") && strings.Count(suffix, ".") >= 2
	norm := suffix
	if archived {
		norm = suffix[:len(suffix)-4]
	}
	return verInfo{name: name, dir: dir, group: dir + "\x00" + m[1] + norm, stamp: t, archived: archived}, true
}

// retentionDelete возвращает версии группы (от новых к старым), которые пора удалить.
// or — удалить, если нарушено любое из заданных ограничений; and — только если нарушены все заданные.
func retentionDelete(vers []verInfo, now time.Time, keepMax int, keepAge time.Duration, logic string) []verInfo {
	if keepMax <= 0 && keepAge <= 0 {
		return nil
	}
	sorted := append([]verInfo(nil), vers...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].stamp.After(sorted[j].stamp) })
	var del []verInfo
	for i, v := range sorted {
		overCount := keepMax > 0 && i+1 > keepMax
		overAge := keepAge > 0 && now.Sub(v.stamp) > keepAge
		var drop bool
		switch {
		case keepMax > 0 && keepAge > 0 && logic == "and":
			drop = overCount && overAge
		case keepMax > 0 && keepAge > 0:
			drop = overCount || overAge
		case keepMax > 0:
			drop = overCount
		default:
			drop = overAge
		}
		if drop {
			del = append(del, v)
		}
	}
	return del
}

func sanitizeName(s string) string {
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`\/:*?"<>|`, r) || r < 32 {
			return '_'
		}
		return r
	}, s)
	s = strings.Trim(s, " ._")
	if s == "" {
		return "root"
	}
	return s
}

// bkPrefix — подпапка в резервной папке для источника №i ("" — прямо в корень).
func (r *Rule) bkPrefix(i int) string {
	e := r.Endpoints[i]
	if r.SubDirs == "never" || e.Mask != "" || e.IsFile {
		return ""
	}
	if r.SubDirs != "always" && len(r.Source) < 2 {
		return ""
	}
	name := e.FS.Base(e.Dir)
	if e.FS.Local() {
		if vn := filepath.VolumeName(e.Dir); vn != "" && strings.TrimRight(e.Dir, `\/`) == vn {
			name = strings.TrimRight(vn, ":")
		}
	}
	return sanitizeName(name)
}

type bjob struct {
	si, tj int
	key    string // ключ в источнике
	bk     string // ключ в базе
	logRel string
	dstRel string
	f      FInfo
	del    bool
	sig    Sig
	had    bool
}

func compKey(ep int, key string) string { return strconv.Itoa(ep) + "\x00" + key }

func splitComp(c string) (int, string) {
	i := strings.IndexByte(c, 0)
	ep, _ := strconv.Atoi(c[:i])
	return ep, c[i+1:]
}

func (en *Engine) backupPass(r *Rule, rt *ruleRT, st *State, full bool, raws []rawEv, started time.Time) (time.Duration, error) {
	n := len(r.Endpoints)
	var srcs, tgts []int
	for i := 0; i < n; i++ {
		if r.Source[i] {
			srcs = append(srcs, i)
		} else {
			tgts = append(tgts, i)
		}
	}
	if len(srcs) == 0 || len(tgts) == 0 {
		return 0, errors.New("в режиме backup нужен хотя бы один источник и один резервный путь")
	}
	// ---- состояние источников
	var only map[int]map[string]string
	if full || rt.cache == nil {
		cache := make([]*epCache, n)
		for i, e := range r.Endpoints {
			if !r.Source[i] {
				cache[i] = newCache()
				continue
			}
			c, err := scanGuarded(r, i, e)
			if err != nil {
				rt.cache = nil
				return 0, fmt.Errorf("сканирование источника %s: %w", e.Raw, err)
			}
			cache[i] = c
		}
		rt.cache = cache
	} else {
		only = map[int]map[string]string{}
		add := func(ep int, key, rel string) {
			if only[ep] == nil {
				only[ep] = map[string]string{}
			}
			only[ep][key] = rel
		}
		for ck, rel := range rt.pend {
			ep, key := splitComp(ck)
			add(ep, key, rel)
		}
		byEp := map[int][]rawEv{}
		for _, ev := range raws {
			if ev.ep < n && r.Source[ev.ep] {
				byEp[ev.ep] = append(byEp[ev.ep], ev)
			}
		}
		for ep, evs := range byEp {
			out := map[string]string{}
			if err := en.resolveEvents(r, rt, evs, out); err != nil {
				rt.cache = nil
				return 0, err
			}
			for k, v := range out {
				add(ep, k, v)
			}
		}
		for ep, keys := range only {
			for key, rel := range keys {
				if err := en.refreshSourceKey(r, rt, ep, key, rel); err != nil {
					rt.cache = nil
					return 0, err
				}
			}
		}
		total := 0
		for _, k := range only {
			total += len(k)
		}
		if total == 0 {
			rt.pend = map[string]string{}
			return 0, nil
		}
	}
	// ---- имена на резервных путях: схема меток [linux_case], если источник — Linux, а резерв — Windows
	if r.caseMode == "mapped" {
		files := make([]map[string]FInfo, 0, len(srcs))
		for _, si := range srcs {
			m := map[string]FInfo{}
			pre := r.bkPrefix(si)
			for k, f := range rt.cache[si].files {
				m[joinRel(pre, k)] = f
			}
			files = append(files, m)
		}
		rt.caseIdx = r.buildCaseIndex(files)
	}
	// ---- план
	now := time.Now()
	tol := r.tol()
	hot := map[string]string{}
	var jobs []*bjob
	for _, tj := range tgts {
		tid := epID(r.Endpoints[tj])
		sigs := st.BK[tid]
		for _, si := range srcs {
			sid := epID(r.Endpoints[si])
			pre := r.bkPrefix(si)
			c := rt.cache[si]
			keySet := map[string]string{}
			if only == nil {
				for k := range c.files {
					keySet[k] = ""
				}
				for bk := range sigs {
					if strings.HasPrefix(bk, sid+"|") {
						keySet[bk[len(sid)+1:]] = ""
					}
				}
			} else {
				for k, rel := range only[si] {
					keySet[k] = rel
				}
			}
			keys := make([]string, 0, len(keySet))
			for k := range keySet {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, key := range keys {
				f, present := c.files[key]
				bk := sid + "|" + key
				sg, had := sigs[bk]
				if !present {
					if had && r.Deleted == "version" {
						jobs = append(jobs, &bjob{si: si, tj: tj, key: key, bk: bk, del: true, sig: sg, had: true,
							dstRel: r.relFor(rt, tj, joinRel(pre, key), joinRel(pre, key))})
					}
					continue
				}
				logRel := r.logical(si, f.Rel)
				if isHot(f.MTime, now) {
					hot[compKey(si, key)] = logRel
					continue
				}
				if had && sg.S == f.Size && absI64(sg.M-f.MTime) <= tol {
					continue
				}
				jobs = append(jobs, &bjob{si: si, tj: tj, key: key, bk: bk, logRel: logRel, f: f, sig: sg, had: had,
					dstRel: r.relFor(rt, tj, joinRel(pre, key), joinRel(pre, logRel))})
			}
		}
	}
	// ---- защита: массовый перевод в версии при пустом/отключённом источнике
	dels := 0
	for _, j := range jobs {
		if j.del {
			dels++
		}
	}
	totalSigs := 0
	for _, tj := range tgts {
		totalSigs += len(st.BK[epID(r.Endpoints[tj])])
	}
	if dels >= 5 && totalSigs > 0 && dels*100 > r.MaxDeletePct*totalSigs {
		rt.cache = nil
		return 0, fmt.Errorf("защита: удалённых в источнике файлов %d из %d (лимит %d%%): переводить их в версии не буду. Проверьте источник; если это нормально — увеличьте MaxDeletePercent", dels, totalSigs, r.MaxDeletePct)
	}
	// ---- выполнение
	var ps passStats
	failed := map[string]string{}
	touchedDirs := map[int]map[string]bool{}
	for _, j := range jobs {
		if err := en.execBackup(r, st, j, &ps, touchedDirs); err != nil {
			if errors.Is(err, errSourceChanged) {
				ps.pending++
				hot[compKey(j.si, j.key)] = j.logRel
			} else {
				ps.failed++
				failed[compKey(j.si, j.key)] = j.logRel
				en.logf(r.Name, "ERROR", "резерв %s: %v", j.dstRel, err)
			}
		}
	}
	// ---- версии: ограничения по количеству и возрасту, сжатие
	if !en.dry {
		for tj, dirs := range touchedDirs {
			for dir := range dirs {
				en.retentionDir(r, tj, dir, now)
			}
		}
		if (r.KeepMax > 0 || r.KeepAge > 0 || (r.Archive == "zip" && r.ArchiveAfter > 0)) && time.Since(rt.lastRetention) > time.Hour {
			rt.lastRetention = time.Now()
			for _, tj := range tgts {
				en.retentionTree(r, tj, now)
			}
		}
	}
	rt.smu.Lock()
	rt.copied += int64(ps.copied)
	rt.deleted += int64(ps.deleted)
	rt.failed += int64(ps.failed)
	if ps.copied+ps.deleted > 0 {
		rt.lastChange = time.Now()
	}
	rt.smu.Unlock()
	rt.pend = map[string]string{}
	for k, v := range hot {
		rt.pend[k] = v
	}
	for k, v := range failed {
		rt.pend[k] = v
	}
	if len(jobs) > 0 || ps.failed > 0 {
		en.logf(r.Name, "INFO", "резерв: скопировано %d, переведено в версии %d, ошибок %d, отложено %d, за %v", ps.copied, ps.deleted, ps.failed, ps.pending, time.Since(started).Round(time.Millisecond))
	}
	var retry time.Duration
	switch {
	case len(failed) > 0:
		retry = 30 * time.Second
	case len(hot) > 0:
		retry = settle + time.Second
	}
	if ps.failed > 0 {
		return retry, fmt.Errorf("ошибок при резервировании: %d (см. журнал)", ps.failed)
	}
	return retry, nil
}

// refreshSourceKey обновляет кэш источника по одному файлу.
func (en *Engine) refreshSourceKey(r *Rule, rt *ruleRT, ep int, key, rel string) error {
	c, e := rt.cache[ep], r.Endpoints[ep]
	use := rel
	if old, ok := c.files[key]; ok {
		use = old.Rel
	} else {
		use = r.relFor(rt, ep, key, rel)
	}
	fi, ok, err := statEntry(r, e, use)
	if err != nil {
		return fmt.Errorf("проверка %s: %w", r.abs(e, use), err)
	}
	if ok {
		c.files[key] = fi
	} else {
		delete(c.files, key)
	}
	return nil
}

func (en *Engine) execBackup(r *Rule, st *State, j *bjob, ps *passStats, touched map[int]map[string]bool) error {
	te := r.Endpoints[j.tj]
	tf := te.FS
	tid := epID(te)
	dst := tf.Join(te.Dir, tf.FromRel(j.dstRel))
	if touched[j.tj] == nil {
		touched[j.tj] = map[string]bool{}
	}
	touched[j.tj][tf.Dir(dst)] = true

	var existing fs.FileInfo
	if err := r.op(j.tj, func() (e error) { existing, e = tf.Lstat(dst); return }); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if j.del { // источник удалён: актуальный файл тоже становится версией
		if existing == nil {
			st.delSig(tid, j.bk)
			return nil
		}
		en.logf(r.Name, "INFO", "источник удалён, файл переведён в версию: %s", dst)
		if !en.dry {
			if _, err := en.versionOld(r, j.tj, dst, time.Unix(0, j.sig.M)); err != nil {
				return err
			}
			st.delSig(tid, j.bk)
		}
		ps.deleted++
		return nil
	}
	if existing != nil {
		if !j.had {
			// первое знакомство: такой же файл уже лежит в резерве — просто запоминаем
			if en.sameBackup(r, j, dst, existing) {
				if !en.dry {
					st.setSig(tid, j.bk, Sig{S: j.f.Size, M: j.f.MTime})
				}
				return nil
			}
			en.logf(r.Name, "INFO", "в резерве другой файл с таким именем, он станет версией: %s", dst)
		}
		stamp := existing.ModTime()
		if j.had {
			stamp = time.Unix(0, j.sig.M)
		}
		if !en.dry {
			if _, err := en.versionOld(r, j.tj, dst, stamp); err != nil {
				return err
			}
		}
	}
	src := r.abs(r.Endpoints[j.si], j.f.Rel)
	en.logf(r.Name, "INFO", "резерв: %s -> %s", src, dst)
	if err := en.copyFile(r, j.si, src, j.f, j.tj, dst, nil); err != nil {
		return err
	}
	if !en.dry {
		st.setSig(tid, j.bk, Sig{S: j.f.Size, M: j.f.MTime})
	}
	ps.copied++
	return nil
}

// sameBackup: файл в резерве совпадает с источником (по размеру и времени, а на облаке — по содержимому).
func (en *Engine) sameBackup(r *Rule, j *bjob, dst string, ex fs.FileInfo) bool {
	if ex.Size() != j.f.Size {
		return false
	}
	if r.mtimeReliable(j.tj) && absI64(ex.ModTime().UnixNano()-j.f.MTime) <= r.tol() {
		return true
	}
	h1, e1 := hashFile(r.Endpoints[j.si].FS, r.abs(r.Endpoints[j.si], j.f.Rel))
	h2, e2 := hashFile(r.Endpoints[j.tj].FS, dst)
	return e1 == nil && e2 == nil && h1 == h2
}

// versionOld переименовывает актуальный файл резерва в версию с датой его изменения.
func (en *Engine) versionOld(r *Rule, tj int, dst string, stamp time.Time) (string, error) {
	tf := r.Endpoints[tj].FS
	dir, base := tf.Dir(dst), tf.Base(dst)
	var vp string
	for n := 1; ; n++ {
		vp = tf.Join(dir, versionName(base, stamp, n))
		_, e1 := tf.Lstat(vp)
		_, e2 := tf.Lstat(vp + ".zip")
		if errors.Is(e1, fs.ErrNotExist) && errors.Is(e2, fs.ErrNotExist) {
			break
		}
		if n > 1000 {
			return "", errors.New("не удалось подобрать имя версии")
		}
	}
	if err := r.op(tj, func() error { return tf.Rename(dst, vp) }); err != nil {
		return "", err
	}
	if r.Archive == "zip" && r.ArchiveAfter == 0 && !strings.HasSuffix(strings.ToLower(vp), ".zip") {
		if zp, err := zipVersion(r, tj, vp, base, stamp); err != nil {
			en.logf(r.Name, "WARN", "не удалось сжать версию %s: %v (оставлена без сжатия)", vp, err)
		} else {
			vp = zp
		}
	}
	return vp, nil
}

// zipVersion сжимает файл в zip рядом (имя + ".zip") и удаляет исходный.
func zipVersion(r *Rule, tj int, path, inner string, mt time.Time) (string, error) {
	tf := r.Endpoints[tj].FS
	zp := path + ".zip"
	tmp := tf.Join(tf.Dir(path), "LocalSyncExt-"+time.Now().Format("20060102-150405")+"-"+tf.Base(zp))
	in, err := tf.Open(path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := tf.Create(tmp, true)
	if err != nil {
		return "", err
	}
	zw := zip.NewWriter(out)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: inner, Method: zip.Deflate, Modified: mt})
	if err == nil {
		_, err = io.Copy(w, in)
	}
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		tf.Remove(tmp)
		return "", err
	}
	if err := tf.Rename(tmp, zp); err != nil {
		tf.Remove(tmp)
		return "", err
	}
	in.Close()
	if err := tf.Remove(path); err != nil {
		return zp, err
	}
	return zp, nil
}

// retentionDir применяет ограничения и сжатие ко всем версиям в одной папке резерва.
func (en *Engine) retentionDir(r *Rule, tj int, dir string, now time.Time) {
	tf := r.Endpoints[tj].FS
	var ents []fs.DirEntry
	if err := r.op(tj, func() (e error) { ents, e = tf.ReadDir(dir); return }); err != nil {
		return
	}
	groups := map[string][]verInfo{}
	for _, d := range ents {
		if d.IsDir() {
			continue
		}
		if v, ok := parseVersionName(dir, d.Name()); ok {
			groups[v.group] = append(groups[v.group], v)
		}
	}
	en.applyRetention(r, tj, groups, now)
}

func (en *Engine) applyRetention(r *Rule, tj int, groups map[string][]verInfo, now time.Time) {
	tf := r.Endpoints[tj].FS
	for _, vers := range groups {
		del := retentionDelete(vers, now, r.KeepMax, r.KeepAge, r.Retention)
		gone := map[string]bool{}
		for _, v := range del {
			p := tf.Join(v.dir, v.name)
			if err := r.op(tj, func() error { return tf.Remove(p) }); err == nil {
				gone[v.name] = true
				en.logf(r.Name, "INFO", "версия удалена по ограничению: %s", p)
			}
		}
		if r.Archive == "zip" && r.ArchiveAfter > 0 {
			for _, v := range vers {
				if gone[v.name] || v.archived || strings.HasSuffix(strings.ToLower(v.name), ".zip") || now.Sub(v.stamp) < r.ArchiveAfter {
					continue
				}
				p := tf.Join(v.dir, v.name)
				inner := v.name
				if m := verRe.FindStringSubmatch(v.name); m != nil {
					inner = m[1] + m[4] // настоящее имя файла без отметки версии
				}
				if _, err := zipVersion(r, tj, p, inner, v.stamp); err != nil {
					en.logf(r.Name, "WARN", "не удалось сжать версию %s: %v", p, err)
				}
			}
		}
	}
}

// retentionTree проходит по всей резервной папке (раз в час) и применяет ограничения к версиям.
func (en *Engine) retentionTree(r *Rule, tj int, now time.Time) {
	e := r.Endpoints[tj]
	groups := map[string][]verInfo{}
	_ = walkFS(e.FS, e.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if v, ok := parseVersionName(e.FS.Dir(p), d.Name()); ok {
			groups[v.group] = append(groups[v.group], v)
		}
		return nil
	})
	en.applyRetention(r, tj, groups, now)
}
