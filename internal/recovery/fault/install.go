//go:build faultinject

package fault

// Install replaces the active hook. It exists only in builds with the
// faultinject tag, so a production binary has no way to install a hook.
// Call it from an init function of a faultinject-tagged file.
func Install(h Hook) { active = h }
