package execenv

// watchMemEvents: no cgroups on macOS (oomwatch_linux.go).
func watchMemEvents(string, func(), <-chan struct{}) bool { return false }
