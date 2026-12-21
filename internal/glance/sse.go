package glance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// sseClient represents a single browser tab connected to the live update stream.
// Each tab subscribes to the page it shows, so it only receives updates for
// that page's widgets.
type sseClient struct {
	ch   chan string
	page *page
}

func (a *application) sseRegisterClient(c *sseClient) {
	a.sseMu.Lock()
	a.sseClients[c] = struct{}{}
	a.sseMu.Unlock()
}

func (a *application) sseUnregisterClient(c *sseClient) {
	a.sseMu.Lock()
	delete(a.sseClients, c)
	a.sseMu.Unlock()
}

// handleSSEUpdates streams widget-update events to the browser so that widget
// content refreshes in place instead of requiring a manual page reload.
func (a *application) handleSSEUpdates(w http.ResponseWriter, r *http.Request) {
	if a.handleUnauthorizedResponse(w, r, showUnauthorizedJSON) {
		return
	}

	if !a.DynamicUpdateEnabled {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	pg, exists := a.slugToPage[r.URL.Query().Get("page")]
	if !exists {
		http.Error(w, "unknown page", http.StatusNotFound)
		return
	}

	if !pg.DynamicUpdatesEnabled() {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	fmt.Fprintf(w, ": connected\n\n")
	flusher.Flush()

	client := &sseClient{
		ch:   make(chan string, 16),
		page: pg,
	}
	a.sseRegisterClient(client)
	defer a.sseUnregisterClient(client)

	// Widgets with long cache durations can leave the connection silent for
	// a long time, which some intermediaries (proxies, CDNs, NATs) treat as
	// dead and close. A steady heartbeat keeps bytes flowing so it isn't
	// mistaken for an idle connection and dropped.
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case msg := <-client.ch:
			fmt.Fprintf(w, "event: widget-update\ndata: %s\n\n", msg)
			flusher.Flush()
		case <-heartbeat.C:
			fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// sseUpdateLoop periodically checks the pages that connected tabs are viewing
// for outdated widgets and pushes any changes to those tabs. Pages that nobody
// has open are not updated, so their widgets make no upstream requests.
func (a *application) sseUpdateLoop(ctx context.Context) {
	if !a.DynamicUpdateEnabled {
		return
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.sseCheckAndPushUpdates(ctx)
		}
	}
}

func (a *application) sseBroadcastWidgetUpdate(pg *page, msg string) {
	a.sseMu.RLock()
	defer a.sseMu.RUnlock()

	for c := range a.sseClients {
		if c.page != pg {
			continue
		}

		select {
		case c.ch <- msg:
		default:
			// The tab is not reading fast enough. It catches up with the
			// next change of this widget or on its next page load.
		}
	}
}

func (a *application) sseViewedPages() []*page {
	a.sseMu.RLock()
	defer a.sseMu.RUnlock()

	seen := make(map[*page]struct{})
	pages := make([]*page, 0, 2)

	for c := range a.sseClients {
		if _, ok := seen[c.page]; ok {
			continue
		}

		seen[c.page] = struct{}{}
		pages = append(pages, c.page)
	}

	return pages
}

// sseCheckAndPushUpdates starts one update run per viewed page. A page that is
// still busy (for example a widget waiting on a slow upstream) is skipped
// instead of waited on, so it never delays updates for other pages.
func (a *application) sseCheckAndPushUpdates(ctx context.Context) {
	for _, pg := range a.sseViewedPages() {
		a.sseInFlightMu.Lock()
		if a.sseInFlight[pg] {
			a.sseInFlightMu.Unlock()
			continue
		}
		a.sseInFlight[pg] = true
		a.sseInFlightMu.Unlock()

		go func(pg *page) {
			defer func() {
				a.sseInFlightMu.Lock()
				delete(a.sseInFlight, pg)
				a.sseInFlightMu.Unlock()
			}()

			a.sseUpdatePage(ctx, pg)
		}(pg)
	}
}

func pageTopLevelWidgets(pg *page) []widget {
	all := make([]widget, 0, len(pg.HeadWidgets))
	all = append(all, pg.HeadWidgets...)

	for c := range pg.Columns {
		all = append(all, pg.Columns[c].Widgets...)
	}

	return all
}

// sseForgetPage drops the remembered HTML of a page's widgets. Call it when
// the widgets were updated outside the SSE loop (a normal page load), because
// tabs that were already open did not receive that content. The next SSE run
// then pushes the current HTML even if it equals what was pushed before.
func (a *application) sseForgetPage(pg *page) {
	a.sseLastHTMLMu.Lock()
	defer a.sseLastHTMLMu.Unlock()

	for _, w := range pageTopLevelWidgets(pg) {
		delete(a.sseLastHTML, w.GetID())
	}
}

func (a *application) sseUpdatePage(ctx context.Context, pg *page) {
	pg.mu.Lock()
	defer pg.mu.Unlock()

	now := time.Now()
	outdated := make([]widget, 0)

	for _, w := range pageTopLevelWidgets(pg) {
		if w.requiresUpdate(&now) {
			outdated = append(outdated, w)
		}
	}

	if len(outdated) == 0 {
		return
	}

	var wg sync.WaitGroup
	for _, w := range outdated {
		wg.Add(1)
		go func(w widget) {
			defer wg.Done()
			w.update(ctx)
		}(w)
	}
	wg.Wait()

	if ctx.Err() != nil {
		return
	}

	type payload struct {
		WidgetID uint64 `json:"widgetId"`
		HTML     string `json:"html"`
	}

	for _, w := range outdated {
		html := string(w.Render())

		// Many widgets refresh on a timer but return the same content.
		// Skipping unchanged HTML saves bandwidth and a needless DOM morph.
		a.sseLastHTMLMu.Lock()
		unchanged := a.sseLastHTML[w.GetID()] == html
		a.sseLastHTML[w.GetID()] = html
		a.sseLastHTMLMu.Unlock()

		if unchanged {
			continue
		}

		msg, err := json.Marshal(payload{WidgetID: w.GetID(), HTML: html})
		if err != nil {
			continue
		}

		a.sseBroadcastWidgetUpdate(pg, string(msg))
	}
}
