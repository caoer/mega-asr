package session

import (
	"slices"
	"testing"
	"time"
)

func TestUnrecorded(t *testing.T) {
	sec := time.Second
	ms := time.Millisecond
	iv := func(from, to time.Duration) interval { return interval{from, to} }
	for _, c := range []struct {
		name         string
		window       interval
		main, backup []interval
		want         []interval
	}{
		{
			name:   "empty window",
			window: iv(0, 0),
			want:   nil,
		},
		{
			name:   "fully covered by main",
			window: iv(0, 5*sec),
			main:   []interval{iv(0, 5*sec)},
			want:   nil,
		},
		{
			name:   "opening up to 1s is left out",
			window: iv(0, 5*sec),
			main:   []interval{iv(1*sec, 5*sec)},
			want:   nil,
		},
		{
			name:   "opening over 1s is kept",
			window: iv(0, 5*sec),
			main:   []interval{iv(1*sec+10*ms, 5*sec)},
			want:   []interval{iv(0, 1*sec+10*ms)},
		},
		{
			name:   "opening covered by backup within 1s",
			window: iv(0, 5*sec),
			main:   nil,
			backup: []interval{iv(450*ms, 5*sec)},
			want:   nil,
		},
		{
			name:   "opening backup late over 1s",
			window: iv(0, 5*sec),
			main:   nil,
			backup: []interval{iv(1300*ms, 5*sec)},
			want:   []interval{iv(0, 1300*ms)},
		},
		{
			name:   "short first word then dropout is not an opening (Finding 3)",
			window: iv(0, 4*sec),
			main:   []interval{iv(0, 200*ms), iv(2400*ms, 4*sec)},
			backup: []interval{iv(1000*ms, 4*sec)},
			want:   []interval{iv(200*ms, 1000*ms)},
		},
		{
			name:   "interior under 0.5s is left out",
			window: iv(0, 5*sec),
			main:   []interval{iv(0, 2*sec), iv(2490*ms, 5*sec)},
			want:   nil,
		},
		{
			name:   "interior 0.5s or more is kept",
			window: iv(0, 5*sec),
			main:   []interval{iv(0, 2*sec), iv(2500*ms, 5*sec)},
			want:   []interval{iv(2*sec, 2500*ms)},
		},
		{
			name:   "tail end difference under 0.5s is left out",
			window: iv(0, 5*sec),
			backup: []interval{iv(0, 4560*ms)},
			want:   nil,
		},
		{
			name:   "tail missing 0.5s or more is kept",
			window: iv(0, 5*sec),
			backup: []interval{iv(0, 4500*ms)},
			want:   []interval{iv(4500*ms, 5*sec)},
		},
		{
			name:   "main and backup overlap and cover middle gap",
			window: iv(0, 6*sec),
			main:   []interval{iv(0, 2*sec), iv(4*sec, 6*sec)},
			backup: []interval{iv(1500*ms, 4500*ms)},
			want:   nil,
		},
		{
			name:   "main absent and backup has middle gap (Finding 1)",
			window: iv(0, 4500*ms),
			main:   nil,
			backup: []interval{iv(0, 1*sec), iv(3500*ms, 4500*ms)},
			want:   []interval{iv(1*sec, 3500*ms)},
		},
		{
			name:   "multiple gaps across window",
			window: iv(0, 10*sec),
			main:   []interval{iv(1500*ms, 3*sec), iv(6*sec, 8*sec)},
			backup: []interval{iv(2500*ms, 4*sec)},
			want:   []interval{iv(0, 1500*ms), iv(4*sec, 6*sec), iv(8*sec, 10*sec)},
		},
		{
			name:   "intervals outside window are clamped",
			window: iv(0, 3*sec),
			main:   []interval{iv(-100*ms, 3500*ms)},
			want:   nil,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := unrecordedGaps(c.window, c.main, c.backup)
			if !slices.Equal(got, c.want) {
				t.Fatalf("unrecordedGaps(%v, %v, %v) = %v, want %v", c.window, c.main, c.backup, got, c.want)
			}
		})
	}
}
