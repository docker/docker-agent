package chat

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
)

type stubSidebarMetrics struct {
	collapsed       bool
	preferredWidth  int
	clampWidth      func(width, innerWidth int) int
	collapsedHeight func(contentWidth int) int
}

func (s stubSidebarMetrics) IsCollapsed() bool      { return s.collapsed }
func (s stubSidebarMetrics) GetPreferredWidth() int { return s.preferredWidth }
func (s stubSidebarMetrics) ClampWidth(width, innerWidth int) int {
	if s.clampWidth != nil {
		return s.clampWidth(width, innerWidth)
	}
	return min(width, innerWidth/2)
}

func (s stubSidebarMetrics) CollapsedHeight(contentWidth int) int {
	if s.collapsedHeight != nil {
		return s.collapsedHeight(contentWidth)
	}
	return 3
}

func TestSidebarLayoutGeometry(t *testing.T) {
	t.Parallel()

	t.Run("vertical right", func(t *testing.T) {
		sl := sidebarLayout{
			mode:          sidebarVertical,
			sidebarOnLeft: false,
			innerWidth:    120,
			chatWidth:     90,
			sidebarWidth:  30,
			sidebarStartX: 91,
			handleX:       90,
			chatHeight:    40,
			sidebarHeight: 40,
		}
		assert.Equal(t, 90, sl.dividerX(30))
		assert.Equal(t, 119, sl.dividerX(0))
		assert.True(t, sl.isOnHandle(90))
		assert.False(t, sl.isOnHandle(89))
		assert.False(t, sl.isInSidebar(90))
		assert.True(t, sl.isInSidebar(91))
		assert.False(t, sl.isInBand(0))
		assert.True(t, sl.showToggle())
	})

	t.Run("vertical left", func(t *testing.T) {
		sl := sidebarLayout{
			mode:          sidebarVertical,
			sidebarOnLeft: true,
			innerWidth:    120,
			chatWidth:     90,
			chatStartX:    30,
			sidebarWidth:  30,
			sidebarStartX: 0,
			handleX:       29,
			chatHeight:    40,
			sidebarHeight: 40,
		}
		assert.Equal(t, 29, sl.dividerX(30))
		assert.Equal(t, 0, sl.dividerX(0))
		assert.True(t, sl.isOnHandle(29))
		assert.True(t, sl.isInSidebar(0))
		assert.True(t, sl.isInSidebar(28))
		assert.False(t, sl.isInSidebar(29))
		assert.False(t, sl.isInSidebar(30))
		assert.True(t, sl.showToggle())
	})

	t.Run("collapsed top band", func(t *testing.T) {
		sl := sidebarLayout{
			mode:          sidebarCollapsed,
			bandAtBottom:  false,
			chatHeight:    37,
			sidebarHeight: 3,
		}
		assert.False(t, sl.isOnHandle(0))
		assert.False(t, sl.isInSidebar(0))
		assert.Equal(t, 0, sl.bandY())
		assert.True(t, sl.isInBand(0))
		assert.True(t, sl.isInBand(2))
		assert.False(t, sl.isInBand(3))
		assert.Equal(t, 1, sl.bandContentY(1))
		assert.True(t, sl.showToggle())
	})

	t.Run("narrow bottom band", func(t *testing.T) {
		sl := sidebarLayout{
			mode:          sidebarCollapsedNarrow,
			bandAtBottom:  true,
			chatHeight:    36,
			sidebarHeight: 4,
		}
		assert.False(t, sl.isOnHandle(0))
		assert.False(t, sl.isInSidebar(0))
		assert.Equal(t, 36, sl.bandY())
		assert.False(t, sl.isInBand(35))
		assert.True(t, sl.isInBand(36))
		assert.True(t, sl.isInBand(39))
		assert.False(t, sl.isInBand(40))
		assert.Equal(t, 0, sl.bandContentY(37))
		assert.False(t, sl.showToggle())
	})
}

func TestLayoutStateZeroValue(t *testing.T) {
	t.Parallel()

	var l layoutState
	assert.False(t, l.sidebarHidden())
	assert.False(t, l.hasSize())
	w, h := l.size()
	assert.Zero(t, w)
	assert.Zero(t, h)
	assert.False(t, l.needsRelayout(nil, nil))

	settings := msgtypes.LayoutSettings{SidebarPosition: msgtypes.SidebarLeft, HideUsage: true}
	l.applySettings(settings, nil)
	assert.Equal(t, settings, l.settings)
}

func TestLayoutStateCompute(t *testing.T) {
	t.Parallel()

	t.Run("leanMode and hideSidebar skip sidebar metrics and clamp chatHeight", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			leanMode    bool
			hideSidebar bool
		}{
			{name: "lean", leanMode: true},
			{name: "hideSidebar", hideSidebar: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				l := layoutState{
					width:       160,
					height:      0,
					leanMode:    tc.leanMode,
					hideSidebar: tc.hideSidebar,
				}
				assert.True(t, l.sidebarHidden())
				sl := l.compute(nil, nil)
				assert.Equal(t, sidebarLayout{
					mode:       sidebarCollapsedNarrow,
					innerWidth: 160 - appPaddingHorizontal,
					chatWidth:  160 - appPaddingHorizontal,
					chatHeight: 1,
				}, sl)
			})
		}
	})

	t.Run("wide vertical right and default with previewWidth", func(t *testing.T) {
		sb := stubSidebarMetrics{preferredWidth: 30}
		for _, pos := range []msgtypes.SidebarPosition{"", msgtypes.SidebarRight} {
			l := layoutState{
				width:    160,
				height:   40,
				settings: msgtypes.LayoutSettings{SidebarPosition: pos},
			}
			inner := 160 - appPaddingHorizontal

			sl := l.compute(sb, nil)
			require.Equal(t, sidebarVertical, sl.mode)
			assert.False(t, sl.sidebarOnLeft)
			assert.Equal(t, 30, sl.sidebarWidth)
			assert.Equal(t, inner-30, sl.chatWidth)
			assert.Equal(t, 0, sl.chatStartX)
			assert.Equal(t, inner-30, sl.handleX)
			assert.Equal(t, inner-30+toggleColumnWidth, sl.sidebarStartX)
			assert.Equal(t, 40, sl.chatHeight)
			assert.Equal(t, 40, sl.sidebarHeight)

			preview := l.compute(sb, func(int) int { return 44 })
			assert.Equal(t, 44, preview.sidebarWidth)
			assert.Equal(t, inner-44, preview.chatWidth)
			assert.Equal(t, inner-44, preview.handleX)
		}
	})

	t.Run("wide vertical left", func(t *testing.T) {
		sb := stubSidebarMetrics{preferredWidth: 32}
		l := layoutState{
			width:    160,
			height:   40,
			settings: msgtypes.LayoutSettings{SidebarPosition: msgtypes.SidebarLeft},
		}
		inner := 160 - appPaddingHorizontal

		sl := l.compute(sb, nil)
		require.Equal(t, sidebarVertical, sl.mode)
		assert.True(t, sl.sidebarOnLeft)
		assert.Equal(t, 32, sl.sidebarWidth)
		assert.Equal(t, 0, sl.sidebarStartX)
		assert.Equal(t, 31, sl.handleX)
		assert.Equal(t, 32, sl.chatStartX)
		assert.Equal(t, inner-32, sl.chatWidth)
	})

	t.Run("wide collapsed reserves toggle column", func(t *testing.T) {
		var gotContentWidth int
		sb := stubSidebarMetrics{
			collapsed: true,
			collapsedHeight: func(contentWidth int) int {
				gotContentWidth = contentWidth
				return 4
			},
		}
		l := layoutState{
			width:    140,
			height:   30,
			settings: msgtypes.LayoutSettings{SidebarPosition: msgtypes.SidebarRight},
		}
		inner := 140 - appPaddingHorizontal

		sl := l.compute(sb, nil)
		require.Equal(t, sidebarCollapsed, sl.mode)
		assert.Equal(t, inner-toggleColumnWidth, sl.sidebarWidth)
		assert.Equal(t, sl.sidebarWidth, gotContentWidth)
		assert.Equal(t, inner, sl.chatWidth)
		assert.Equal(t, 4, sl.sidebarHeight)
		assert.Equal(t, 26, sl.chatHeight)
	})

	t.Run("narrow and forced band positions preserve edge and floor chatHeight", func(t *testing.T) {
		sb := stubSidebarMetrics{
			collapsedHeight: func(int) int { return 10 },
		}

		narrow := layoutState{
			width:    minWindowWidth - 1,
			height:   8,
			settings: msgtypes.LayoutSettings{SidebarPosition: msgtypes.SidebarRight},
		}
		sl := narrow.compute(sb, nil)
		require.Equal(t, sidebarCollapsedNarrow, sl.mode)
		assert.False(t, sl.bandAtBottom)
		assert.Equal(t, narrow.width-appPaddingHorizontal, sl.sidebarWidth)
		assert.Equal(t, 10, sl.sidebarHeight)
		assert.Equal(t, 1, sl.chatHeight)

		bottom := layoutState{
			width:    160,
			height:   30,
			settings: msgtypes.LayoutSettings{SidebarPosition: msgtypes.SidebarBottom},
		}
		sl = bottom.compute(sb, nil)
		require.Equal(t, sidebarCollapsedNarrow, sl.mode)
		assert.True(t, sl.bandAtBottom)
		assert.Equal(t, 20, sl.chatHeight)

		top := layoutState{
			width:    160,
			height:   30,
			settings: msgtypes.LayoutSettings{SidebarPosition: msgtypes.SidebarTop},
		}
		sl = top.compute(sb, nil)
		require.Equal(t, sidebarCollapsedNarrow, sl.mode)
		assert.False(t, sl.bandAtBottom)
		assert.Equal(t, 20, sl.chatHeight)
	})
}

func TestLayoutStateNeedsRelayout(t *testing.T) {
	t.Parallel()

	sb := stubSidebarMetrics{preferredWidth: 30}
	l := layoutState{width: 0, height: 40}
	assert.False(t, l.needsRelayout(sb, nil), "unsized state never requests relayout")

	l.width = 160
	assert.True(t, l.needsRelayout(sb, nil), "differs from zero applied layout")

	l.applied = l.compute(sb, nil)
	assert.False(t, l.needsRelayout(sb, nil), "matches applied layout")

	sb.preferredWidth = 36
	assert.True(t, l.needsRelayout(sb, nil), "drifted layout requests relayout")
}

func TestLayoutStateShouldResetResize(t *testing.T) {
	t.Parallel()

	base := sidebarLayout{
		mode:          sidebarVertical,
		sidebarOnLeft: false,
		handleX:       90,
		chatHeight:    40,
	}

	tests := []struct {
		name            string
		next            sidebarLayout
		fromSidebarDrag bool
		dragging        bool
		want            bool
	}{
		{
			name:            "fromSidebarDrag never resets",
			next:            sidebarLayout{mode: sidebarVertical, handleX: 80, chatHeight: 40},
			fromSidebarDrag: true,
			dragging:        true,
			want:            false,
		},
		{
			name:     "unchanged layout never resets",
			next:     base,
			dragging: true,
			want:     false,
		},
		{
			name: "mode transition out of vertical resets",
			next: sidebarLayout{mode: sidebarCollapsed, handleX: 90, chatHeight: 40},
			want: true,
		},
		{
			name: "chatHeight change resets",
			next: sidebarLayout{mode: sidebarVertical, handleX: 90, chatHeight: 35},
			want: true,
		},
		{
			name:     "active drag resets on layout change",
			next:     sidebarLayout{mode: sidebarVertical, sidebarOnLeft: true, handleX: 30, chatHeight: 40},
			dragging: true,
			want:     true,
		},
		{
			name: "same-side handleX shift resets",
			next: sidebarLayout{mode: sidebarVertical, sidebarOnLeft: false, handleX: 85, chatHeight: 40},
			want: true,
		},
		{
			name: "opposite-side flip without drag or height change does not reset",
			next: sidebarLayout{mode: sidebarVertical, sidebarOnLeft: true, handleX: 30, chatHeight: 40},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := layoutState{applied: base}
			assert.Equal(t, tt.want, l.shouldResetResize(tt.next, tt.fromSidebarDrag, tt.dragging))
		})
	}
}
