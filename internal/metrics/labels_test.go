package metrics

import (
	"fmt"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// madeUp is values no app sends: many, long, empty, of another type, and no
// valid text.
func madeUp() []any {
	out := []any{"", " ", "PLAY", "play ", "mount\n", "\xff\xfe", "a\x00b",
		strings.Repeat("x", 100_000), "v10", "v-1", "721p", "-11800x", "x-11800",
		"-1180", "-118000", "1005", "99999", 7, 2.5, true, nil,
		map[string]any{"a": "b"}, []any{"play"}}
	for i := range 500 {
		out = append(out, fmt.Sprintf("made_up_%d", i), fmt.Sprintf("v%d", i+10),
			fmt.Sprintf("%dp", 10_000+i), fmt.Sprintf("%d", 20_000+i))
	}
	return out
}

// counted is what the counter c holds under exactly the labels.
func counted(t *testing.T, c prometheus.Collector, labels ...string) float64 {
	t.Helper()
	m := map[string]string{}
	for i := 0; i < len(labels); i += 2 {
		m[labels[i]] = labels[i+1]
	}
	return read(t, c, m).value
}

func TestMadeUpWordsMakeNoSeries(t *testing.T) {
	PlayerEvents.Reset()
	MediaErrors.Reset()
	QualitySwitches.Reset()
	n := 0
	for _, v := range madeUp() {
		if s, ok := v.(string); ok {
			OnPlayerEvent(s, nil, "")
			n++
		}
		OnPlayerEvent("media_error", map[string]any{"name": v}, "")
		OnPlayerEvent("quality_switch", map[string]any{"from": v, "to": v}, "")
	}
	m := len(madeUp())
	for _, c := range []struct {
		name string
		vec  *prometheus.CounterVec
		got  float64
		want int
	}{
		{"media errors", MediaErrors, counted(t, MediaErrors, "code", "unknown"), m},
		{"quality switches", QualitySwitches, counted(t, QualitySwitches, "from", "unknown", "to", "unknown"), m},
		{"events of a made-up kind", PlayerEvents, counted(t, PlayerEvents, "kind", "unknown"), n},
	} {
		if int(c.got) != c.want {
			t.Errorf("%s: %v counted as unknown, want %d", c.name, c.got, c.want)
		}
	}
	// unknown, and for the events the two real kinds that carried the words.
	for _, c := range []struct {
		name string
		c    prometheus.Collector
		want int
	}{{"kind", PlayerEvents, 3}, {"code", MediaErrors, 1}, {"from and to", QualitySwitches, 1}} {
		if got := seriesIn(t, c.c); got != c.want {
			t.Errorf("%s: %d series, want %d", c.name, got, c.want)
		}
	}
}

// The one open form, AVPlayer's numbers, fits 100 values and no more.
func TestTheSeriesStayBounded(t *testing.T) {
	MediaErrors.Reset()
	for i := -200_000; i <= 20_000; i++ {
		OnPlayerEvent("media_error", map[string]any{"name": fmt.Sprint(i)}, "")
	}
	// 100 of AVPlayer's form, Shaka's 165 numbers, unknown.
	if got := seriesIn(t, MediaErrors); got != 100+165+1 {
		t.Errorf("%d series after every number, want %d", got, 100+165+1)
	}
	if got, max := len(qualities)+len(playModes), 28; got != max {
		t.Errorf("%d qualities, want %d", got, max)
	}
}

// What the apps send today, each under its own name.
func TestWhatTheAppsSendKeepsItsName(t *testing.T) {
	PlayerEvents.Reset()
	MediaErrors.Reset()
	QualitySwitches.Reset()
	kinds := strings.Fields(`
		app_start audio_select audio_switch auth_device_flow_completed
		auth_device_flow_failed auth_device_flow_started auth_signin_cancelled
		auth_signin_completed auth_signin_failed auth_signin_started
		auto_play_next auto_play_next_held auto_play_next_on_end
		auto_play_next_preview auto_skip_cancelled auto_skip_credits
		auto_skip_intro auto_skip_recap bandwidth binge_intro_undo
		binge_pre_skip binge_prewarm buffering_end bug_report_manual
		circuit_breaker continue_watching_remove episode_watched_toggle
		fault_apidur_fallback fault_dedup fault_recover fault_skip first_frame
		hls_fatal level_switch library_filter_change like_toggle mark_watched
		media_error mount pause play play_next_preview playback_complete
		playback_error playback_rate_change playback_reload playback_retry
		quality_fallback quality_switch rebuffer rebuffer_quality_fallback
		resume_accept resume_decline retry screen_view search_submit seek
		setting_change skip_back skip_forward skip_segment speed_select
		stall_recover startup_timeout stream_token_renew subtitle_auto
		subtitle_forced subtitle_select tab_resume_reload trailer_launch
		trailer_play unmount waiting watched_toggle watchlist_create
		watchlist_delete watchlist_list_toggle watchlist_rename watchlist_toggle
		zap_complete zap_dwell zap_expand zap_impression zap_mute_toggle
		zap_save zap_session_end zap_session_start zap_skip zap_skip_fast`)
	for _, k := range kinds {
		OnPlayerEvent(k, nil, "")
		// media_error and quality_switch count themselves once more below.
		if got := counted(t, PlayerEvents, "kind", k); got != 1 {
			t.Errorf("kind %s: counted %v times under its name", k, got)
		}
	}
	for _, name := range []string{"ABORTED", "NETWORK", "DECODE", "SRC_NOT_SUPPORTED",
		"MEDIA_ERR_DECODE", "fragLoadError", "bufferStalledError",
		"ERROR_CODE_DECODING_FAILED", "ERROR_CODE_IO_BAD_HTTP_STATUS", "3016", "-11800"} {
		OnPlayerEvent("media_error", map[string]any{"name": name}, "")
		if got := counted(t, MediaErrors, "code", name); got != 1 {
			t.Errorf("media error %s: counted %v times under its name", name, got)
		}
	}
	for _, q := range []string{"auto", "high", "medium", "low", "v0", "v1", "v9",
		"720p", "2160p", "packaged", "passthrough", "remux", "transcode"} {
		OnPlayerEvent("quality_switch", map[string]any{"from": q, "to": "low"}, "")
		OnPlayerEvent("quality_switch", map[string]any{"from": "high", "to": q}, "")
		if counted(t, QualitySwitches, "from", q, "to", "low") < 1 ||
			counted(t, QualitySwitches, "from", "high", "to", q) < 1 {
			t.Errorf("quality %s: not counted under its name", q)
		}
	}
}

// The labels of qoe.go, held to their lists the same way.
func TestMadeUpWordsMakeNoPlaybackQualitySeries(t *testing.T) {
	resetQoE()
	for _, v := range madeUp() {
		c, _ := v.(string)
		p := map[string]any{"mode": v, "phase": v, "resume": v, "client": v,
			"startup_ms": 1000, "duration_ms": 1000, "frag_ttfb_ms": 100, "bps": 1e6}
		for _, k := range []string{"first_frame", "startup_timeout", "rebuffer", "bandwidth"} {
			OnPlayerEvent(k, p, c)
		}
	}
	for name, c := range map[string]struct {
		c   prometheus.Collector
		max int
	}{
		// mode unknown; resume unknown, true or false (1 and 0 are booleans);
		// device desktop, mobile or tv.
		"startup":          {StartupSeconds, 3},
		"startup timeouts": {StartupTimeouts, 1},
		"rebuffers":        {Rebuffers, 1},
		"rebuffer seconds": {RebufferSeconds, 1},
		"bandwidth":        {BandwidthMbps, 3},
		"segment ttfb":     {SegmentTTFBSeconds, 3},
	} {
		if got := seriesIn(t, c.c); got < 1 || got > c.max {
			t.Errorf("%s: %d series, want at most %d", name, got, c.max)
		}
	}
}
