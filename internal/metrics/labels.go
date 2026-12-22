package metrics

import (
	"regexp"
	"strings"
)

// The words of a player's event are the client's to choose, and every new
// label value is a series that stays until the process ends. So a label
// takes a value only from the lists and forms below; anything else is
// counted as other. The event itself is logged as it came.
const other = "unknown"

// set is the words of the given texts.
func set(words ...string) map[string]bool {
	m := map[string]bool{}
	for _, w := range words {
		for _, f := range strings.Fields(w) {
			m[f] = true
		}
	}
	return m
}

// The kinds of event the apps send. A new one is added here; until then it
// is counted as unknown.
var eventKinds = set(
	// the players
	`mount unmount play pause waiting seek retry
	first_frame startup_timeout rebuffer bandwidth level_switch buffering_end
	stall_recover media_error hls_fatal circuit_breaker tab_resume_reload
	stream_token_renew playback_error playback_retry playback_reload
	playback_complete fault_dedup fault_apidur_fallback fault_skip fault_recover
	quality_switch quality_fallback rebuffer_quality_fallback
	audio_switch audio_select subtitle_select subtitle_auto subtitle_forced
	playback_rate_change speed_select skip_forward skip_back skip_segment
	auto_skip_intro auto_skip_recap auto_skip_credits auto_skip_cancelled
	auto_play_next auto_play_next_preview auto_play_next_on_end
	auto_play_next_held play_next_preview
	binge_prewarm binge_pre_skip binge_intro_undo
	mark_watched trailer_play resume_accept resume_decline`,
	// Zap
	`zap_session_start zap_session_end zap_impression zap_dwell zap_skip
	zap_skip_fast zap_complete zap_expand zap_save zap_mute_toggle`,
	// the apps around the players
	`app_start screen_view search_submit library_filter_change setting_change
	bug_report_manual trailer_launch continue_watching_remove watched_toggle
	episode_watched_toggle watchlist_toggle watchlist_list_toggle like_toggle
	watchlist_create watchlist_rename watchlist_delete
	auth_signin_started auth_signin_completed auth_signin_cancelled
	auth_signin_failed auth_device_flow_started auth_device_flow_completed
	auth_device_flow_failed`,
)

// The names of media errors.
var mediaErrorNames = set(
	// The browser's MediaError, as the web player and the Android TV app
	// name it, and as its constants are called.
	`ABORTED NETWORK DECODE SRC_NOT_SUPPORTED
	MEDIA_ERR_ABORTED MEDIA_ERR_NETWORK MEDIA_ERR_DECODE
	MEDIA_ERR_SRC_NOT_SUPPORTED`,
	// hls.js 1.6, ErrorDetails.
	`keySystemNoKeys keySystemNoAccess keySystemNoSession
	keySystemNoConfiguredLicense keySystemLicenseRequestFailed
	keySystemServerCertificateRequestFailed
	keySystemServerCertificateUpdateFailed keySystemSessionUpdateFailed
	keySystemStatusOutputRestricted keySystemStatusInternalError
	keySystemDestroyMediaKeysError keySystemDestroyCloseSessionError
	keySystemDestroyRemoveSessionError manifestLoadError manifestLoadTimeOut
	manifestParsingError manifestIncompatibleCodecsError levelEmptyError
	levelLoadError levelLoadTimeOut levelParsingError levelSwitchError
	audioTrackLoadError audioTrackLoadTimeOut subtitleTrackLoadError
	subtitleTrackLoadTimeOut fragLoadError fragLoadTimeOut fragDecryptError
	fragParsingError fragGap remuxAllocError keyLoadError keyLoadTimeOut
	bufferAddCodecError bufferIncompatibleCodecsError bufferAppendError
	bufferAppendingError bufferStalledError bufferFullError bufferSeekOverHole
	bufferNudgeOnStall assetListLoadError assetListLoadTimeout
	assetListParsingError interstitialAssetItemError internalException aborted
	attachMediaError`,
	// Media3 1.5, PlaybackException.getErrorCodeName.
	`ERROR_CODE_INVALID_STATE ERROR_CODE_BAD_VALUE ERROR_CODE_PERMISSION_DENIED
	ERROR_CODE_NOT_SUPPORTED ERROR_CODE_DISCONNECTED
	ERROR_CODE_AUTHENTICATION_EXPIRED ERROR_CODE_PREMIUM_ACCOUNT_REQUIRED
	ERROR_CODE_CONCURRENT_STREAM_LIMIT ERROR_CODE_PARENTAL_CONTROL_RESTRICTED
	ERROR_CODE_NOT_AVAILABLE_IN_REGION ERROR_CODE_SKIP_LIMIT_REACHED
	ERROR_CODE_SETUP_REQUIRED ERROR_CODE_END_OF_PLAYLIST
	ERROR_CODE_CONTENT_ALREADY_PLAYING ERROR_CODE_UNSPECIFIED
	ERROR_CODE_REMOTE_ERROR ERROR_CODE_BEHIND_LIVE_WINDOW ERROR_CODE_TIMEOUT
	ERROR_CODE_FAILED_RUNTIME_CHECK ERROR_CODE_IO_UNSPECIFIED
	ERROR_CODE_IO_NETWORK_CONNECTION_FAILED
	ERROR_CODE_IO_NETWORK_CONNECTION_TIMEOUT
	ERROR_CODE_IO_INVALID_HTTP_CONTENT_TYPE ERROR_CODE_IO_BAD_HTTP_STATUS
	ERROR_CODE_IO_FILE_NOT_FOUND ERROR_CODE_IO_NO_PERMISSION
	ERROR_CODE_IO_CLEARTEXT_NOT_PERMITTED
	ERROR_CODE_IO_READ_POSITION_OUT_OF_RANGE
	ERROR_CODE_PARSING_CONTAINER_MALFORMED
	ERROR_CODE_PARSING_MANIFEST_MALFORMED
	ERROR_CODE_PARSING_CONTAINER_UNSUPPORTED
	ERROR_CODE_PARSING_MANIFEST_UNSUPPORTED ERROR_CODE_DECODER_INIT_FAILED
	ERROR_CODE_DECODER_QUERY_FAILED ERROR_CODE_DECODING_FAILED
	ERROR_CODE_DECODING_FORMAT_EXCEEDS_CAPABILITIES
	ERROR_CODE_DECODING_FORMAT_UNSUPPORTED
	ERROR_CODE_DECODING_RESOURCES_RECLAIMED ERROR_CODE_AUDIO_TRACK_INIT_FAILED
	ERROR_CODE_AUDIO_TRACK_WRITE_FAILED
	ERROR_CODE_AUDIO_TRACK_OFFLOAD_WRITE_FAILED
	ERROR_CODE_AUDIO_TRACK_OFFLOAD_INIT_FAILED ERROR_CODE_DRM_UNSPECIFIED
	ERROR_CODE_DRM_SCHEME_UNSUPPORTED ERROR_CODE_DRM_PROVISIONING_FAILED
	ERROR_CODE_DRM_CONTENT_ERROR ERROR_CODE_DRM_LICENSE_ACQUISITION_FAILED
	ERROR_CODE_DRM_DISALLOWED_OPERATION ERROR_CODE_DRM_SYSTEM_ERROR
	ERROR_CODE_DRM_DEVICE_REVOKED ERROR_CODE_DRM_LICENSE_EXPIRED
	ERROR_CODE_VIDEO_FRAME_PROCESSOR_INIT_FAILED
	ERROR_CODE_VIDEO_FRAME_PROCESSING_FAILED`,
	// Shaka Player, shaka.util.Error.Code: its errors have numbers, no names.
	`1000 1001 1002 1003 1004 1006 1007 1008 1009 1010 1011
	2000 2001 2003 2004 2005 2007 2008 2009 2010 2011 2012 2013 2014 2017
	3000 3001 3002 3003 3004 3005 3006 3007 3008 3009 3010 3011 3012 3013
	3014 3015 3016 3017 3018 3019 3023 3024 3025 3026
	4000 4001 4002 4003 4004 4005 4006 4007 4008 4009 4010 4012 4015 4016
	4017 4018 4020 4023 4024 4025 4026 4027 4028 4032 4033 4036 4037 4038
	4039 4040 4041 4042 4045 4048 4049 4050 4051 4052 4053 4054 4055 4056
	4057 4058 4059 4060 4063 4064 4065 4066 4067 4068 4069 4070 4071
	5006
	6000 6001 6002 6003 6004 6005 6006 6007 6008 6010 6012 6013 6014 6015
	6016 6017 6018 6019 6020
	7000 7001 7002 7003 7004 7005 7006 7007
	8000 8001 8002 8003 8004 8005 8006
	9000 9001 9002 9003 9004 9005 9007 9008 9011 9012 9013 9014 9015 9016
	9017 9018 9019 9020 9021
	10000 10002 10004 10007 10008 10009 10010`,
)

// AVPlayer's errors are numbers of AVFoundationErrorDomain, from -11800 down:
// an open set, so a form that 100 values fit.
var avErrorCode = regexp.MustCompile(`^-118[0-9]{2}$`)

// The qualities of a switch: what a player asks chino-stream for (auto, a
// step of the on-the-fly ladder, or one rendition of a package, v0 to v9),
// a height, or the play mode it left.
var qualities = set(
	`auto high medium low`,
	`v0 v1 v2 v3 v4 v5 v6 v7 v8 v9`,
	`240p 360p 480p 540p 576p 720p 1080p 1440p 2160p 4320p`,
)

func kindLabel(kind string) string {
	if eventKinds[kind] {
		return kind
	}
	return other
}

func mediaErrorLabel(p map[string]any) string {
	name, _ := p["name"].(string)
	if mediaErrorNames[name] || avErrorCode.MatchString(name) {
		return name
	}
	return other
}

func qualityLabel(p map[string]any, key string) string {
	q, _ := p[key].(string)
	if qualities[q] || playModes[q] {
		return q
	}
	return other
}
