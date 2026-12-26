package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/oglenyaboss/aux-player/internal/library"
	"github.com/oglenyaboss/aux-player/internal/provider"
	"github.com/oglenyaboss/aux-player/internal/stage"
)

type saveQueueState struct {
	known  bool
	id     string
	name   string
	ids    []string
	setGen int
}

type saveQueueDoneMsg struct {
	serial    int
	setGen    int
	ids       []string
	start     int
	confirmed int
	id        string
	name      string
	created   bool
	err       error
}

func queueSaveID(t provider.Track) string {
	id := saveTrackID(t)
	if id == "" || (t.CatalogID == "" && strings.HasPrefix(id, "i.")) {
		return ""
	}
	return id
}

func queueSaveableIDs(tracks []provider.Track) []string {
	ids := make([]string, 0, len(tracks))
	for _, t := range tracks {
		if id := queueSaveID(t); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func queueIDsPrefix(prefix, ids []string) bool {
	if len(prefix) > len(ids) {
		return false
	}
	for i, id := range prefix {
		if ids[i] != id {
			return false
		}
	}
	return true
}

func queueSaveName(m *Model, tracks []provider.Track) string {
	q := strings.TrimSpace(m.vibeAIP.m.Query())
	if q == "" {
		for _, t := range tracks {
			if t.Title != "" {
				q = t.Title
				break
			}
		}
	}
	return vibeAIPlaylistName(q)
}

func (m *Model) startSaveQueue(auto bool) tea.Cmd {
	return m.planSaveQueue(auto, nil)
}

func (m *Model) planSaveQueue(auto bool, boundary []string) tea.Cmd {
	v := m.vibeAIP.m
	tracks := append([]provider.Track(nil), m.queueTracks...)
	ids := queueSaveableIDs(tracks)
	if m.saveFlight {
		if auto {
			m.saveRefill = append([]string{}, ids...)
		} else {
			v.SetNotice(stage.Tr("уже сохраняю…", "already saving…"))
		}
		return nil
	}
	if boundary != nil {
		if !queueIDsPrefix(boundary, ids) {
			m.appendLog("[save] deferred refill no longer prefixes the queue")
			return nil
		}
		ids = boundary
	}
	if len(ids) == 0 {
		if !auto {
			v.SetNotice(stage.Tr("✗ очередь нельзя сохранить — нет треков из каталога", "✗ the queue cannot be saved — no catalog tracks"))
		} else {
			m.appendLog("[save] automatic queue save skipped: no catalog tracks")
		}
		return nil
	}
	saved := m.queueSave
	valid := saved.known && saved.setGen == m.queueSetGen
	if valid && queueIDsPrefix(saved.ids, ids) {
		tail := ids[len(saved.ids):]
		if len(tail) == 0 {
			if !auto {
				v.SetNotice(fmt.Sprintf(stage.Tr("очередь уже в ♫ %s", "the queue is already in ♫ %s"), saved.name))
			}
			return nil
		}
		if saved.id == "" {
			if !auto {
				v.SetNotice(fmt.Sprintf(stage.Tr("✗ ♫ %s нельзя дополнить — нет ID плейлиста", "✗ ♫ %s cannot be extended — no playlist ID"), saved.name))
			} else {
				m.appendLog("[save] automatic queue save skipped: playlist has no ID")
			}
			return nil
		}
		return m.saveQueueAppendCmd(saved, ids, tail)
	}
	if auto {
		return nil
	}
	return m.saveQueueCreateCmd(queueSaveName(m, tracks), ids)
}

func (m *Model) saveQueueCreateCmd(name string, ids []string) tea.Cmd {
	m.saveSerial++
	m.saveFlight = true
	serial := m.saveSerial
	setGen := m.queueSetGen
	sent := append([]string(nil), ids...)
	prov := m.provider
	m.vibeAIP.m.SetNotice(stage.Tr("сохраняю в Apple Music…", "saving to Apple Music…"))
	return func() tea.Msg {
		if prov == nil {
			return saveQueueDoneMsg{serial: serial, setGen: setGen, ids: sent, name: name, created: true, err: fmt.Errorf("no provider")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		pl, err := prov.CreatePlaylist(ctx, name, sent)
		if err != nil {
			return saveQueueDoneMsg{serial: serial, setGen: setGen, ids: sent, name: name, created: true, err: err}
		}
		return saveQueueDoneMsg{serial: serial, setGen: setGen, ids: sent, confirmed: len(sent), id: pl.ID, name: name, created: true}
	}
}

func (m *Model) saveQueueAppendCmd(saved saveQueueState, ids, tail []string) tea.Cmd {
	m.saveSerial++
	m.saveFlight = true
	serial := m.saveSerial
	setGen := m.queueSetGen
	sent := append([]string(nil), ids...)
	target := append([]string(nil), tail...)
	prov := m.provider
	return func() tea.Msg {
		if prov == nil {
			return saveQueueDoneMsg{serial: serial, setGen: setGen, ids: sent, start: len(saved.ids), id: saved.id, name: saved.name, err: fmt.Errorf("no provider")}
		}
		confirmed := 0
		for _, id := range target {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := prov.AddToPlaylist(ctx, saved.id, id)
			cancel()
			if err != nil {
				return saveQueueDoneMsg{serial: serial, setGen: setGen, ids: sent, start: len(saved.ids), confirmed: confirmed, id: saved.id, name: saved.name, err: err}
			}
			confirmed++
		}
		return saveQueueDoneMsg{serial: serial, setGen: setGen, ids: sent, start: len(saved.ids), confirmed: confirmed, id: saved.id, name: saved.name}
	}
}

func (m *Model) queueSaveCacheCmd(id string) tea.Cmd {
	store := m.musicLibrary()
	if store == nil {
		return nil
	}
	if id != "" {
		store.Forget(library.Playlist, id)
	}
	return m.musicCheck(musicTarget{kind: library.Playlists}, false)
}

func (m *Model) handleSaveQueueDone(msg saveQueueDoneMsg) tea.Cmd {
	var cmds []tea.Cmd
	if msg.err == nil || msg.confirmed > 0 {
		if cmd := m.queueSaveCacheCmd(msg.id); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	batch := func() tea.Cmd {
		switch len(cmds) {
		case 0:
			return nil
		case 1:
			return cmds[0]
		}
		return tea.Batch(cmds...)
	}
	if msg.serial != m.saveSerial {
		return batch()
	}
	m.saveFlight = false
	boundary := m.saveRefill
	m.saveRefill = nil
	if msg.setGen != m.queueSetGen {
		m.appendLog("[save] stale queue save dropped after a queue replacement")
		return batch()
	}
	v := m.vibeAIP.m
	if msg.err != nil {
		m.appendLog(fmt.Sprintf("[save] queue playlist error: %v", msg.err))
		if !msg.created && msg.confirmed > 0 && m.queueSave.known &&
			msg.start == len(m.queueSave.ids) && msg.start+msg.confirmed <= len(msg.ids) {
			m.queueSave.ids = append(append([]string(nil), m.queueSave.ids...), msg.ids[msg.start:msg.start+msg.confirmed]...)
		}
		v.SetNotice(stage.Tr("✗ плейлист: ", "✗ playlist: ") + msg.err.Error())
		return batch()
	}
	if msg.created {
		m.queueSave = saveQueueState{known: true, id: msg.id, name: msg.name, ids: append([]string(nil), msg.ids...), setGen: msg.setGen}
		v.SetNotice(fmt.Sprintf(stage.Tr("создан ♫ %s · %d треков", "created ♫ %s · %d tracks"), msg.name, len(msg.ids)))
	} else {
		end := min(msg.start+msg.confirmed, len(msg.ids))
		m.queueSave = saveQueueState{known: true, id: msg.id, name: msg.name, ids: append([]string(nil), msg.ids[:end]...), setGen: msg.setGen}
		v.SetNotice(fmt.Sprintf("+%d → ♫ %s", msg.confirmed, msg.name))
	}
	m.appendLog(fmt.Sprintf("[save] queue playlist %q +%d", msg.name, msg.confirmed))
	if boundary != nil {
		if cmd := m.planSaveQueue(true, boundary); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return batch()
}
