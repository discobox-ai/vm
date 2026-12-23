package fake

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine/local"
)

// A fake guest is a host process, so its service listens on the host, on a
// Unix socket of the instance's own. A port would be any process's to take
// between the VM's create and its service's listen; a path in a directory of
// the instance's is not.
const (
	// serviceSocketName records where the instance's service socket is:
	// socketName, in the instance's directory, or an absolute path outside it.
	serviceSocketName = "service.path"
	socketName        = "guest.sock"
	// servicePortName holds the loopback port of the service of a VM that
	// was made with one, which it keeps.
	servicePortName = "service.port"
	// maxSocketPath is the longest path a Unix socket may have on every
	// host: macOS's sun_path holds 104 bytes, Linux's 108.
	maxSocketPath = 103
)

// pickServiceSocket records the instance's service socket: socketName in its
// directory, or, where that path is too long for a socket, a path in a
// temporary directory of the instance's own, which Boot makes. It is picked
// once, so the service's address is the same for every boot.
func pickServiceSocket(dir string) error {
	record := socketName
	if len(filepath.Join(dir, socketName)) > maxSocketPath {
		record = filepath.Join(os.TempDir(), "dvm-svc-"+fsutil.RandomHex(8), "s")
	}
	return os.WriteFile(filepath.Join(dir, serviceSocketName), []byte(record), 0o600)
}

// serviceSocket is the path of the service socket of the VM in dir, or "" for
// a VM that has a port instead. outside reports a socket in a temporary
// directory. One in dir is found from dir, however dir is spelled.
func serviceSocket(dir string) (path string, outside bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, serviceSocketName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", false, nil
	case err != nil:
		return "", false, err
	case string(data) == socketName:
		return filepath.Join(dir, socketName), false, nil
	}
	return string(data), true, nil
}

// checkSocketDir refuses a temporary directory that another user could have
// made or can write in. A path in a shared temporary directory is anyone's to
// make once the host clears it away.
func checkSocketDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || !private(info) {
		return fmt.Errorf("fake: the service socket's directory %s is not a directory of yours that only you can write in", dir)
	}
	return nil
}

// makeServiceDir makes a socket's temporary directory, where the VM has one
// and it is not there, and checks it.
func makeServiceDir(dir string) error {
	path, outside, err := serviceSocket(dir)
	if err != nil || !outside {
		return err
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return checkSocketDir(filepath.Dir(path))
}

// removeServiceDir removes a socket kept outside the instance's directory,
// and its temporary directory once that is empty. It leaves what it cannot
// remove, and a directory that is not the owner's: neither keeps the VM from
// being removed.
func removeServiceDir(dir string) error {
	path, outside, err := serviceSocket(dir)
	if err != nil || !outside {
		return err
	}
	if checkSocketDir(filepath.Dir(path)) == nil {
		_ = os.Remove(path)
		_ = os.Remove(filepath.Dir(path))
	}
	return nil
}

// Service is the Unix socket Prepare picked, which the instance's shim dials
// as guest.ServicePort, or the loopback port of a VM made with one.
func (*Hypervisor) Service(inst local.InstanceSpec) (string, uint32, error) {
	path, _, err := serviceSocket(inst.Dir)
	if err != nil {
		return "", 0, fmt.Errorf("fake: instance %s service socket: %w", inst.ID, err)
	}
	if path != "" {
		return "unix:" + path, guest.ServicePort, nil
	}
	data, err := os.ReadFile(filepath.Join(inst.Dir, servicePortName))
	if err != nil {
		return "", 0, fmt.Errorf("fake: instance %s is not prepared: %w", inst.ID, err)
	}
	port, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 16)
	if err != nil {
		return "", 0, fmt.Errorf("fake: instance %s service port: %w", inst.ID, err)
	}
	return "tcp:127.0.0.1:" + strconv.FormatUint(port, 10), uint32(port), nil
}
