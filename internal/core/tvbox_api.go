package core

import (
	"context"
	"net/http"
	"strings"
)

// TVSourceInput is POST /api/v1/tvbox/sources, and what the phone remote
// pushes: a subscription, a disk (OpenList or WebDAV), a live playlist, or
// the TMDB key.
type TVSourceInput struct {
	Kind     string `json:"kind"` // sub disk live tmdb
	Name     string `json:"name"`
	URL      string `json:"url"`
	Type     string `json:"type"` // disk: openlist webdav
	Username string `json:"username"`
	Password string `json:"password"`
	Token    string `json:"token"`
}

type TVSourceAdded struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// tvboxAPI is what MyTV answers beyond the shared adapter: its sources,
// disks and live channels (contract §6, /api/v1/tvbox/*).
type tvboxAPI interface {
	// Sources is {subscriptions, disks, lives, activeSubId, tmdbKey}.
	Sources(ctx context.Context) (any, error)
	AddSource(ctx context.Context, in TVSourceInput) (TVSourceAdded, error)
	RemoveSource(ctx context.Context, id, kind string) error
	ActivateSource(ctx context.Context, id string) error
	// DiskList is {entries:[{name,path,isDir,size,isVideo,url}]}.
	DiskList(ctx context.Context, sourceID, path string) (any, error)
	// LiveGroups is {groups:[{name,channels:[{id,name,logo,urls,group}]}]}.
	LiveGroups(ctx context.Context) (any, error)
}

func (c *Core) tvbox() (tvboxAPI, error) {
	a, err := c.modeLocked(ModeTVBox)
	if err != nil {
		return nil, err
	}
	t, ok := a.(tvboxAPI)
	if !ok {
		return nil, ErrUnsupported("MyTV 片源管理尚未接入")
	}
	return t, nil
}

func (c *Core) tvSources(r *http.Request) (any, error) {
	t, err := c.tvbox()
	if err != nil {
		return nil, err
	}
	return t.Sources(r.Context())
}

func (c *Core) tvAddSource(r *http.Request) (any, error) {
	var in TVSourceInput
	if err := decodeBody(r, &in); err != nil {
		return nil, err
	}
	return c.addTVSource(r.Context(), in)
}

// addTVSource adds in and tells the TV's screens.
func (c *Core) addTVSource(ctx context.Context, in TVSourceInput) (TVSourceAdded, error) {
	in.Kind, in.URL = strings.TrimSpace(in.Kind), strings.TrimSpace(in.URL)
	switch in.Kind {
	case "sub", "disk", "live", "tmdb":
	default:
		return TVSourceAdded{}, errBadRequest("kind 只能是 sub、disk、live 或 tmdb")
	}
	if in.URL == "" {
		return TVSourceAdded{}, errBadRequest("缺少地址")
	}
	t, err := c.tvbox()
	if err != nil {
		return TVSourceAdded{}, err
	}
	added, err := t.AddSource(ctx, in)
	if err != nil {
		return added, err
	}
	c.env.events.Emit(EvRemoteSourceAdded, map[string]string{"kind": added.Kind, "name": added.Name})
	return added, nil
}

func (c *Core) tvRemoveSource(r *http.Request) (any, error) {
	t, err := c.tvbox()
	if err != nil {
		return nil, err
	}
	if err := t.RemoveSource(r.Context(), r.PathValue("id"), r.URL.Query().Get("kind")); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

func (c *Core) tvActivate(r *http.Request) (any, error) {
	t, err := c.tvbox()
	if err != nil {
		return nil, err
	}
	if err := t.ActivateSource(r.Context(), r.PathValue("id")); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

func (c *Core) tvDiskList(r *http.Request) (any, error) {
	t, err := c.tvbox()
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	return t.DiskList(r.Context(), q.Get("sourceId"), q.Get("path"))
}

func (c *Core) tvLiveGroups(r *http.Request) (any, error) {
	t, err := c.tvbox()
	if err != nil {
		return nil, err
	}
	return t.LiveGroups(r.Context())
}
