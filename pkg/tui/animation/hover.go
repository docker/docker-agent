package animation

import (
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
)

type hoverItem struct {
	startedAt time.Duration
	from, to  float64
	running   bool
}

// HoverFade tracks independent fade-in/fade-out hover transitions keyed by K
// behind a single shared Runtime subscription. A nil runtime makes all
// operations safe no-ops.
type HoverFade[K comparable] struct {
	ar       *Runtime
	sub      Subscription
	duration time.Duration
	easing   EasingFunc
	items    map[K]*hoverItem
}

// NewHoverFade creates a HoverFade bound to ar with the given duration and easing.
func NewHoverFade[K comparable](ar *Runtime, duration time.Duration, easing EasingFunc) HoverFade[K] {
	if duration <= 0 {
		duration = time.Nanosecond
	}
	if easing == nil {
		easing = Linear
	}
	var sub Subscription
	if ar != nil {
		sub = NewSubscription(ar)
	}
	return HoverFade[K]{
		ar:       ar,
		sub:      sub,
		duration: duration,
		easing:   easing,
	}
}

func (h *HoverFade[K]) fraction(item *hoverItem, now time.Duration) float64 {
	if !item.running {
		return item.to
	}
	return item.from + (item.to-item.from)*ProgressAt(now-item.startedAt, h.duration, h.easing)
}

// Set fades the given target keys toward 1 and all other tracked keys toward 0.
// Zero-valued keys in targets are ignored.
func (h *HoverFade[K]) Set(targets ...K) tea.Cmd {
	if h.ar == nil {
		return nil
	}
	var zero K
	now := h.ar.Now()
	started := false
	for key, item := range h.items {
		if !slices.Contains(targets, key) && item.to != 0 {
			item.from, item.to = h.fraction(item, now), 0
			item.startedAt = now
			item.running = true
			started = true
		}
	}
	for _, key := range targets {
		if key == zero {
			continue
		}
		if h.items == nil {
			h.items = make(map[K]*hoverItem)
		}
		item := h.items[key]
		if item == nil {
			item = &hoverItem{}
			h.items[key] = item
		}
		if item.to != 1 {
			item.from, item.to = h.fraction(item, now), 1
			item.startedAt = now
			item.running = true
			started = true
		}
	}
	if started {
		return h.sub.Start()
	}
	return nil
}

// Fraction returns the current interpolated hover value in [0, 1] for key.
func (h *HoverFade[K]) Fraction(key K) float64 {
	if item := h.items[key]; item != nil {
		return h.fraction(item, h.ar.Now())
	}
	return 0
}

// Len reports how many keys are currently hovered or fading out.
func (h *HoverFade[K]) Len() int { return len(h.items) }

// Tick advances all running hover transitions, prunes keys that finished
// fading to 0, and stops the shared subscription once all fades settle.
// Returns true if any transition was active on this tick.
func (h *HoverFade[K]) Tick() bool {
	if h.ar == nil || len(h.items) == 0 {
		h.sub.Stop()
		return false
	}
	now := h.ar.Now()
	changed := false
	anyRunning := false
	for key, item := range h.items {
		if item.running {
			changed = true
			if now-item.startedAt >= h.duration {
				item.running = false
			} else {
				anyRunning = true
			}
		}
		if !item.running && item.to == 0 {
			delete(h.items, key)
		}
	}
	if !anyRunning {
		h.sub.Stop()
	}
	return changed
}

// Clear immediately cancels all hover transitions, stops the shared
// subscription, and resets tracked keys. Returns true if any keys were present.
func (h *HoverFade[K]) Clear() bool {
	had := len(h.items) > 0
	clear(h.items)
	h.sub.Stop()
	return had
}
