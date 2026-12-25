package notifications

var (
	homeRestoreStopped = noticeText{"homelab.home.restore.stopped", "The restore has stopped",
		"Your homelab is not back yet, but your backup is still there. Open Homelab and choose Continue."}
	homeRestoreStoppedAttention = noticeText{"homelab.home.restore.stopped-attention", "The restore has stopped",
		"Your homelab is not back yet, but your backup is still there. Open Homelab to see what helps."}
)

// HomeRestoreStopped is the line about a set-up that failed while a home was
// being brought back from its backup. It names Continue only where Homelab
// offers it; otherwise the page says what the server or the plan needs.
func HomeRestoreStopped(continues bool) (subject, body string, message map[string]any) {
	if continues {
		return homeRestoreStopped.render(nil)
	}
	return homeRestoreStoppedAttention.render(nil)
}
