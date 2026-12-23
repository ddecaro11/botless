package desk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"botless/client/internal/app"
	"botless/client/internal/policy"
)

// Update is a newer version of the program, to get from URL. Nothing is
// installed without the user: the installer comes from the page, signed.
type Update struct {
	Version string `json:"version"`
	URL     string `json:"url"`
}

func (d *Desk) watchUpdates(ctx context.Context) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		if !d.Core.Policy().DisableUpdates {
			if err := d.checkUpdate(ctx); err != nil {
				d.Log.Debug("updates", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (d *Desk) checkUpdate(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(d.Core.API.BaseURL, "/")+"/v1/app", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var u Update
	if resp.StatusCode != http.StatusOK {
		return nil // a server that does not say
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&u); err != nil {
		return err
	}
	var found *Update
	if policy.Older(app.Version, u.Version) && strings.HasPrefix(u.URL, "https://") {
		found = &u
	}
	d.mu.Lock()
	d.update = found
	d.mu.Unlock()
	d.EmitState()
	return nil
}
