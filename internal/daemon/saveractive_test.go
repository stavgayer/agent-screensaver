package daemon

import "testing"

// The saver process can launch after the didstart notification (macOS 26 starts the
// saver from loginwindow without ScreenSaverEngine), so it learns that a run is on
// from the file, and the file must change on the step that sees the change.
func TestSaverActiveIsWrittenOnTheStepThatSeesIt(t *testing.T) {
	d, p := newTestDaemon(t)
	d.Step(1_000, false)
	if readStateFile(t, p).SaverActive {
		t.Fatal("saver_active = true before the saver started")
	}
	if res := d.Step(1_500, true); !res.StateWritten {
		t.Fatal("the step that saw the saver start did not write the file")
	}
	if !readStateFile(t, p).SaverActive {
		t.Error("saver_active = false while the saver runs")
	}
	if res := d.Step(2_000, false); !res.StateWritten {
		t.Fatal("the step that saw the saver stop did not write the file")
	}
	if readStateFile(t, p).SaverActive {
		t.Error("saver_active = true after the saver stopped")
	}
}
