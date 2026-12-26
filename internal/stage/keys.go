package stage

import "strings"

// Transport is a player key run from the action list: the host owns the real
// player, so the stage asks it to pause, skip or seek by Key name.
type Transport struct{ Key string }

const (
	ruLetters = "йцукенгшщзхъфывапролджэячсмитьбюЙЦУКЕНГШЩЗХЪФЫВАПРОЛДЖЭЯЧСМИТЬБЮ"
	enLetters = "qwertyuiop[]asdfghjkl;'zxcvbnm,.QWERTYUIOP{}ASDFGHJKL:\"ZXCVBNM<>"
)

func latinOf(s string) (string, bool) {
	r := []rune(s)
	if len(r) != 1 {
		return s, false
	}
	for i, x := range []rune(ruLetters) {
		if x == r[0] {
			return string([]rune(enLetters)[i]), true
		}
	}
	return s, false
}

// MapKey maps a key name by the physical key it came from: a Cyrillic letter
// becomes the Latin letter on the same key, "." and "," become "/" and "?".
// The host uses it for the keys the stage declines, so a Russian-layout "т"
// still reaches the player as "n".
func MapKey(k string) string {
	if rest, ok := strings.CutPrefix(k, "ctrl+"); ok {
		if latin, ok := latinOf(rest); ok {
			return "ctrl+" + strings.ToLower(latin)
		}
		return k
	}
	switch k {
	case ".":
		return "/"
	case ",":
		return "?"
	}
	if latin, ok := latinOf(k); ok {
		return latin
	}
	return k
}

// typingForKeys reports whether plain letters are text right now: the intro
// line, a card's own-words field, the palette query and the agent line, the
// settings forms and the onboarding. The open action list and the palette
// menu are lists, not text fields.
func (m *Model) settingsTyping() bool {
	s := m.settings
	if s == nil {
		return false
	}
	if s.mem != nil {
		return s.mem.editing
	}
	if s.form != nil {
		switch s.form.sub {
		case SubURL, SubKey, SubModel:
			return true
		}
	}
	return false
}

func (m *Model) typingForKeys() bool {
	if m.help {
		return false
	}
	if m.mu.open && m.mu.menu.open {
		return false
	}
	if m.settings != nil {
		return m.settingsTyping()
	}
	if m.ph == phOnboard || m.mu.open || m.ph == phIntro {
		return true
	}
	return m.ph == phAsk && m.cardTyping
}

func (m *Model) mapKey(k, text string) (string, string) {
	if strings.HasPrefix(k, "ctrl+") {
		return MapKey(k), ""
	}
	if m.typingForKeys() {
		return k, text
	}
	return MapKey(k), ""
}

// keyEntry is one row of the action list: the key that runs it, how the key
// is captioned, and what it does. kind is set only for list-only entries
// (sort, refresh, follow in the drawer and full looks); every other entry
// runs by dispatching its key, so the list cannot name a key that does
// nothing.
type keyEntry struct {
	key, caption, label, kind string
}

func (m *Model) openActList() bool {
	if len(m.frameEntries()) == 0 {
		return false
	}
	m.help, m.helpSel = true, 0
	return true
}

// actListKey handles a key while the action list is open. The second result
// is the outer Key result when the first is true.
func (m *Model) actListKey(k string) (bool, bool) {
	entries := m.frameEntries()
	if len(entries) == 0 {
		m.help = false
		return false, false
	}
	m.helpSel = max(0, min(m.helpSel, len(entries)-1))
	switch k {
	case "esc", "ctrl+k", "?":
		m.help = false
		return true, true
	case "up", "k":
		m.helpSel = max(0, m.helpSel-1)
		return true, true
	case "down", "j":
		m.helpSel = min(len(entries)-1, m.helpSel+1)
		return true, true
	case "enter":
		e := entries[m.helpSel]
		m.help = false
		return true, m.runEntry(e)
	case "space":
		for _, e := range entries {
			if e.key == k {
				m.help = false
				return true, m.runEntry(e)
			}
		}
		return true, false
	}
	for _, e := range entries {
		if e.kind == "" && e.key == k {
			m.help = false
			return true, m.runEntry(e)
		}
	}
	m.help = false
	return false, false
}

func (m *Model) runEntry(e keyEntry) bool {
	if e.kind != "" {
		switch e.kind {
		case "sort":
			m.mlCycleSort()
			return true
		case "refresh":
			m.mlRetry()
			return true
		case "follow":
			m.mlToggleFollow()
			return true
		case "stopGather":
			m.send(StopGathering{})
			return true
		}
		return false
	}
	if m.dispatchKey(e.key, "") {
		return true
	}
	if !m.o.SelfPlay {
		switch e.key {
		case "space", "n", "p", "left", "right":
			m.send(Transport{Key: e.key})
			return true
		}
	}
	return false
}

// frameEntries is the one table of keys that work on the screen now: the
// action list draws it, and running an entry dispatches its key through the
// same handling a direct press gets.
func (m *Model) settingsEntries() []keyEntry {
	s := m.settings
	back := keyEntry{"esc", "esc", tr("назад", "back"), ""}
	up := keyEntry{"up", "↑", tr("выше", "up"), ""}
	down := keyEntry{"down", "↓", tr("ниже", "down"), ""}
	if s.mem != nil {
		mem := s.mem
		if mem.loading {
			return []keyEntry{back}
		}
		if mem.editing {
			return []keyEntry{{"enter", "enter", tr("готово", "done"), ""}, back}
		}
		var es []keyEntry
		if mem.sel > 0 {
			es = append(es, up)
		}
		if mem.sel < len(mem.entries)-1 {
			es = append(es, down)
		}
		es = append(es, keyEntry{"a", "a", tr("добавить", "add"), ""})
		if len(mem.entries) > 0 {
			es = append(es,
				keyEntry{"enter", "enter", tr("изменить", "edit"), ""},
				keyEntry{"d", "d", tr("удалить", "delete"), ""})
		}
		return append(es, back)
	}
	if s.rated != nil {
		rated := s.rated
		if rated.loading {
			return []keyEntry{back}
		}
		var es []keyEntry
		if rated.sel > 0 {
			es = append(es, up)
		}
		if rated.sel < len(rated.tabSongs())-1 {
			es = append(es, down)
		}
		es = append(es, keyEntry{"tab", "tab", tr("вкладки", "tabs"), ""})
		if rated.sel >= 0 && rated.sel < len(rated.tabSongs()) {
			es = append(es,
				keyEntry{"enter", "enter", tr("переключить", "toggle"), ""},
				keyEntry{"d", "d", tr("убрать", "clear"), ""})
		}
		return append(es, back)
	}
	if s.form != nil {
		f := s.form
		var es []keyEntry
		switch f.sub {
		case SubProvider:
			if f.prov > 0 {
				es = append(es, up)
			}
			if f.prov < len(providers)-1 {
				es = append(es, down)
			}
			es = append(es, keyEntry{"enter", "enter", tr("выбрать", "select"), ""})
		case SubURL, SubKey:
			es = append(es, keyEntry{"enter", "enter", tr("дальше", "next"), ""})
		case SubModel:
			if len(f.models()) > 0 {
				if f.model > 0 {
					es = append(es, up)
				}
				if f.model < len(f.models())-1 {
					es = append(es, down)
				}
				es = append(es, keyEntry{"enter", "enter", tr("выбрать", "select"), ""})
			}
		case SubEffort:
			es = append(es,
				keyEntry{"left", "←", tr("влево", "left"), ""},
				keyEntry{"right", "→", tr("вправо", "right"), ""},
				keyEntry{"enter", "enter", tr("готово", "done"), ""})
		}
		return append(es, back)
	}
	es := []keyEntry{}
	if s.sel > 0 {
		es = append(es, up)
	}
	if s.sel < settingsRowCount(s.lines())-1 {
		es = append(es, down)
	}
	es = append(es, keyEntry{"enter", "enter", tr("изменить", "change"), ""})
	return append(es, keyEntry{"esc", "esc", tr("закрыть настройки", "close settings"), ""})
}

func (m *Model) frameEntries() []keyEntry {
	if m.settings != nil {
		return m.settingsEntries()
	}
	if m.mu.open {
		return m.muEntries()
	}
	if m.ph == phOnboard {
		return nil
	}
	if m.ph == phPlay && m.ly.open {
		es := []keyEntry{
			{"space", "space", tr("пауза / играть", "pause / play"), ""},
			{"n", "n", tr("следующий", "next"), ""},
			{"p", "p", tr("предыдущий", "previous"), ""},
			{"right", "→", tr("перемотка вперёд", "seek forward"), ""},
			{"left", "←", tr("перемотка назад", "seek back"), ""},
			{"t", "t", tr("закрыть слова", "close lyrics"), ""},
		}
		if m.ly.doc != nil && m.ly.errKind == LyricsErrNone {
			es = append(es,
				keyEntry{"up", "↑", tr("выше", "up"), ""},
				keyEntry{"down", "↓", tr("ниже", "down"), ""})
			if m.ly.browse && m.lyricsSeekPrecise() {
				es = append(es, keyEntry{"enter", "enter", tr("сюда", "jump"), ""})
			}
		} else if m.ly.errKind == LyricsErrTemporary && m.ly.doc == nil && !m.ly.loading {
			es = append(es, keyEntry{"enter", "enter", tr("повторить", "retry"), ""})
		}
		escLabel := tr("закрыть слова", "close lyrics")
		if m.ly.browse {
			escLabel = tr("следить", "follow")
		}
		return append(es, keyEntry{"esc", "esc", escLabel, ""})
	}
	switch m.ph {
	case phIntro:
		var es []keyEntry
		if len(m.input) > 0 || m.o.Example != nil {
			es = append(es, keyEntry{"enter", "enter", tr("включить", "play it"), ""})
		}
		es = append(es,
			keyEntry{"tab", "tab", tr("музыка", "music"), ""},
			keyEntry{"ctrl+s", "ctrl+s", tr("настройки", "settings"), ""},
		)
		if len(m.input) > 0 {
			es = append(es, keyEntry{"esc", "esc", tr("очистить запрос", "clear the request"), ""})
		}
		return es
	case phAsk:
		if m.cardTyping {
			return []keyEntry{
				{"enter", "enter", tr("готово", "done"), ""},
				{"esc", "esc", tr("назад", "back"), ""},
			}
		}
		q := m.warmups[m.qi]
		ready := !m.answered && m.qT >= 0.7
		var es []keyEntry
		if ready {
			es = append(es, keyEntry{"enter", "enter", tr("ответить", "answer"), ""})
		}
		if !q.Scale {
			es = append(es,
				keyEntry{"up", "↑", tr("выше", "up"), ""},
				keyEntry{"down", "↓", tr("ниже", "down"), ""},
			)
		}
		if q.Scale || q.trackCard() {
			es = append(es,
				keyEntry{"left", "←", tr("влево", "left"), ""},
				keyEntry{"right", "→", tr("вправо", "right"), ""},
			)
		}
		if ready && q.trackCard() {
			es = append(es,
				keyEntry{"a", "a", tr("всё вместе", "all of them"), ""},
				keyEntry{"/", "/", tr("своё слово", "in your own words"), ""},
				keyEntry{"esc", "esc", tr("ничего из этого", "none of these"), ""},
			)
		}
		return es
	case phPlay:
		es := []keyEntry{
			{"space", "space", tr("пауза / играть", "pause / play"), ""},
			{"n", "n", tr("следующий", "next"), ""},
			{"p", "p", tr("предыдущий", "previous"), ""},
			{"right", "→", tr("перемотка вперёд", "seek forward"), ""},
			{"left", "←", tr("перемотка назад", "seek back"), ""},
			{"/", "/", tr("сказать агенту", "talk to the agent"), ""},
			{"r", "r", tr("новый поток", "new stream"), ""},
			{"m", "m", tr("музыка", "music"), ""},
			{"+", "+", tr("больше такого", "more like this"), ""},
			{"-", "-", tr("меньше такого", "less like this"), ""},
			{"l", "l", tr("в библиотеку", "add to library"), ""},
			{"f", "f", tr("в Favorites", "add to Favorites"), ""},
			{"t", "t", tr("слова", "lyrics"), ""},
			{"w", "w", tr("сохранить очередь", "save queue"), ""},
			{"s", "s", tr("настройки", "settings"), ""},
			{"q", "q", tr("выход (дважды)", "quit (twice)"), ""},
		}
		if m.freshOn {
			es = append(es, keyEntry{"", "ctrl+k", tr("остановить сбор нового потока", "stop gathering the new stream"), "stopGather"})
		}
		if m.cur+1 < len(m.queue) {
			es = append(es,
				keyEntry{"up", "↑", tr("выше", "up"), ""},
				keyEntry{"down", "↓", tr("ниже", "down"), ""},
			)
			if m.qsel > m.cur && m.qsel < len(m.queue) {
				es = append(es,
					keyEntry{"enter", "enter", tr("играть строку", "play the row"), ""},
					keyEntry{"d", "d", tr("убрать строку", "remove the row"), ""},
					keyEntry{"esc", "esc", tr("снять курсор", "drop the cursor"), ""},
				)
			}
		}
		return es
	default:
		escLabel := tr("назад к запросу", "back to the request")
		if m.playedOK && !m.playlist {
			escLabel = tr("вернуться к плееру", "return to player")
		}
		es := []keyEntry{
			{"esc", "esc", escLabel, ""},
		}
		if m.ph == PhDone && m.playlist {
			es = append(es, keyEntry{"r", "r", tr("заново", "start over"), ""})
		}
		es = append(es, keyEntry{"q", "q", tr("выход", "quit"), ""})
		if m.ph == phDone && m.playlist {
			es = append([]keyEntry{
				{"enter", "enter", tr("слушать", "listen"), ""},
				{"w", "w", tr("сохранить очередь", "save queue"), ""},
			}, es...)
		}
		return es
	}
}

func (m *Model) muEntries() []keyEntry {
	if m.mu.mode == mlModeAgent {
		var es []keyEntry
		if strings.TrimSpace(m.mu.list.query) != "" {
			es = append(es, keyEntry{"enter", "enter", tr("отправить агенту", "send to the agent"), ""})
		} else if l, ok := m.mlSelected(); ok && l.kind == mlSteer {
			es = append(es, keyEntry{"enter", "enter", tr("отправить агенту", "send to the agent"), ""})
		}
		es = append(es, keyEntry{"tab", "tab", tr("музыка", "music"), ""})
		n := 0
		for _, l := range m.mlLines() {
			if mlSelectable(l.kind) {
				n++
			}
		}
		if n > 1 {
			sel := -1
			seen := 0
			for i, l := range m.mlLines() {
				if mlSelectable(l.kind) {
					if i == m.mu.list.sel {
						sel = seen
					}
					seen++
				}
			}
			if sel > 0 {
				es = append(es, keyEntry{"up", "↑", tr("выше", "up"), ""})
			}
			if sel >= 0 && sel < n-1 {
				es = append(es, keyEntry{"down", "↓", tr("ниже", "down"), ""})
			}
		}
		return append(es,
			keyEntry{"ctrl+s", "ctrl+s", tr("настройки", "settings"), ""},
			keyEntry{"esc", "esc", tr("закрыть", "close"), ""},
		)
	}
	if m.musicStyle() == musicStylePalette {
		return nil
	}
	es := []keyEntry{
		{"ctrl+n", "ctrl+n", tr("играть следующим", "play next"), ""},
		{"enter", "enter", tr("играть / открыть", "play / open"), ""},
		{"up", "↑", tr("выше", "up"), ""},
		{"down", "↓", tr("ниже", "down"), ""},
		{"ctrl+s", "ctrl+s", tr("настройки", "settings"), ""},
		{"", "ctrl+k", m.mlFollowLabel(), "follow"},
	}
	if m.mlRefreshable() {
		es = append(es, keyEntry{"", "ctrl+k", tr("обновить", "refresh"), "refresh"})
	}
	if canSort(m) {
		es = append(es, keyEntry{"", "ctrl+k", tr("сортировка: ", "sort: ") + m.mu.tabs[m.mu.tab].sort.label(), "sort"})
	}
	es = append(es, keyEntry{"esc", "esc", tr("назад", "back"), ""})
	return es
}

func canSort(m *Model) bool {
	if m.musicStyle() == musicStylePalette {
		return !m.mu.list.root && m.mu.coll == nil && m.mu.list.query == "" && mlSortable(m.mu.tab)
	}
	return m.mu.coll == nil && mlSortable(m.mu.tab)
}
