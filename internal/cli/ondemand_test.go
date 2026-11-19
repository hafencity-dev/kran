package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/service"
)

// statusManager is a service manager with a fixed status.
type statusManager struct {
	st       service.Status
	stErr    error
	startErr error
	starts   int
}

func (m *statusManager) Install(context.Context) (bool, error)                 { return false, nil }
func (m *statusManager) Uninstall(context.Context) error                       { return nil }
func (m *statusManager) Start(context.Context) error                           { m.starts++; return m.startErr }
func (m *statusManager) Stop(context.Context) error                            { return nil }
func (m *statusManager) Restart(context.Context, service.RestartOptions) error { return nil }
func (m *statusManager) Status(context.Context) (service.Status, error)        { return m.st, m.stErr }
func (m *statusManager) Unit() string                                          { return "" }
func (m *statusManager) Refresh(context.Context) (bool, error)                 { return false, nil }

// TestOnDemandStartUsesTheInstalledService: `kran serve --stdio` starts
// an installed service that is not running (never a bare daemon without
// its settings); a service that cannot be started is an error; with none
// installed, with a launch agent that cannot load (no GUI login), or when
// the service manager cannot be asked, the on-demand start works as before.
func TestOnDemandStartUsesTheInstalledService(t *testing.T) {
	for _, c := range []struct {
		name        string
		user, sys   *statusManager
		handled     bool
		err         string
		userStarts  int
		systemStart int
	}{
		{"installed, stopped", &statusManager{st: service.Status{Installed: true}}, &statusManager{}, true, "", 1, 0},
		{"installed, running", &statusManager{st: service.Status{Installed: true, Running: true}}, &statusManager{}, true, "", 0, 0},
		{"installed, cannot start", &statusManager{st: service.Status{Installed: true}, startErr: errors.New("bus gone")}, &statusManager{}, true, "could not be started (bus gone)", 1, 0},
		{"none installed", &statusManager{}, &statusManager{}, false, "", 0, 0},
		{"launch agent without GUI", &statusManager{st: service.Status{Installed: true, NoGUI: true}}, &statusManager{}, false, "", 0, 0},
		{"status unknown", &statusManager{stErr: errors.New("no bus")}, &statusManager{}, false, "", 0, 0},
		{"system service", &statusManager{}, &statusManager{st: service.Status{Installed: true}}, true, "", 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, _, _ := testApp(nil)
			a.ServiceManager = func(system bool) (service.Manager, error) {
				if system {
					return c.sys, nil
				}
				return c.user, nil
			}
			handled, err := a.startInstalledService(context.Background())
			if handled != c.handled || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Fatalf("handled %v err %v", handled, err)
			}
			if c.user.starts != c.userStarts || c.sys.starts != c.systemStart {
				t.Fatalf("starts: user %d system %d", c.user.starts, c.sys.starts)
			}
		})
	}
}
