package tui

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/v0dol4zik/ratbox/internal/store"
)

func (a *App) applySubscription(m subFetchedMsg) tea.Cmd {
	undo := a.store.Checkpoint()
	oldTags := make(map[string]string)
	var cursor string
	if a.nodeIdx < len(a.store.Nodes) {
		cursor = a.store.Nodes[a.nodeIdx].ID
	}
	for _, n := range a.store.Nodes {
		oldTags[n.ID] = n.Tag
	}
	target := a.store.Sub(m.subID)
	changed := true
	if m.add {
		name := m.name
		if name == "" {
			name = m.fname
		}
		target = a.store.AddSubscription(name, m.url, m.nodes)
	} else {
		changed = !nodesEqual(a.store.NodesOfSub(m.subID), m.nodes)
		store.ReplaceSubNodes(a.store, target, m.nodes)
	}
	if m.deviceID != "" {
		target.DeviceID = m.deviceID
	}
	target.LastUpdateUnix = time.Now().Unix()
	if info := m.info; info != nil {
		a.store.UpdateSubMeta(target.ID, info.Upload, info.Download, info.Total, info.Expire, target.LastUpdateUnix)
	}
	if !a.saveEdit(undo) {
		return nil
	}
	latency := make(map[string]int)
	aliases := make(map[string]string)
	renamed := false
	selector, auto := a.selectorNow, a.autoNow
	for i, n := range a.store.Nodes {
		if n.ID == cursor {
			a.nodeIdx = i
		}
		old, ok := oldTags[n.ID]
		if !ok {
			continue
		}
		if ms, ok := a.latency[old]; ok {
			latency[n.Tag] = ms
		}
		if a.store.InProfile(n) {
			if core := a.coreTag(old); core != n.Tag {
				aliases[n.Tag] = core
			}
			if old != n.Tag {
				renamed = true
			}
			if old == selector {
				a.selectorNow = n.Tag
			}
			if old == auto {
				a.autoNow = n.Tag
			}
		}
	}
	a.latency = latency
	if renamed {
		a.cancelTestSweep()
		a.cancelBootstrap()
		a.selectSeq.Add(1)
		if a.running || a.starting {
			a.aliases = aliases
		}
	}
	a.status = fmt.Sprintf("%s: %d nodes%s", target.Name, len(m.nodes), skippedSuffix(m.skipped))
	a.statusErr = m.skipped > 0
	if !changed {
		a.status = fmt.Sprintf("%s: up to date (%d nodes)%s", target.Name, len(m.nodes), skippedSuffix(m.skipped))
	}
	if !changed || !a.subscriptionAffectsTunnel(target.ID) {
		return nil
	}
	a.cancelTestSweep()
	return a.restartAfterImport(undo)
}

func (a *App) restartAfterImport(undo func()) tea.Cmd {
	cmd := a.restartCoreCmd()
	if cmd != nil && a.starting {
		a.rollbackSeq, a.rollbackImport = a.coreSeq, undo
	}
	return cmd
}
