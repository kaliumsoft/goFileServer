package slm

// timeScale makes one policy day count as 1/timeScale real days (test VMs). Set once at startup by SetTimeScale.
var timeScale = 1.0

// SetTimeScale sets the policy time scale from config slm.time_scale; values below 1 keep real time.
func SetTimeScale(scale float64) {
	if scale >= 1 {
		timeScale = scale
	}
}

func slmTimeScale() float64 { return timeScale }
