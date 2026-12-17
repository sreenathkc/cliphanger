package extract

import "testing"

func TestErrorTailDropsBannerAndProgress(t *testing.T) {
	stderr := "ffmpeg version 7.1 Copyright (c) 2000-2024\n  built with Apple clang\n  configuration: --enable-gpl --enable-libx264\n  libavutil      59. 39.100\n" +
		"frame=   10 fps=0.0 q=-0.0 size=N/A time=00:00:01.00\rframe=   20 fps=0.0 q=-0.0 size=N/A time=00:00:02.00\r" +
		"[https @ 0x1] HTTP error 503 Service Unavailable\n" +
		"[in#0 @ 0x2] Error opening input: Server returned 5XX Server Error reply\n"
	got := errorTail(stderr, 6)
	want := "[https @ 0x1] HTTP error 503 Service Unavailable\n[in#0 @ 0x2] Error opening input: Server returned 5XX Server Error reply"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestQuietArgsComeFirst(t *testing.T) {
	args := Source{URL: "http://x/f.mkv"}.inputArgsWithDuration(5, 10)
	if args[0] != "-hide_banner" || args[1] != "-loglevel" || args[2] != "error" {
		t.Errorf("args %v", args)
	}
}
