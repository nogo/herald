package cmd

import (
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"

	"github.com/nogo/herald/internal/sockhttp"
)

// ownerCommands work in directories that the herald user owns, and root may run
// them: a pinned stack is deployed with sudo.
var ownerCommands = map[string]bool{"deploy": true, "down": true, "status": true, "doctor": true}

// actAsOwner turns a process of root into one of the data dir's owner. The herald
// user can plant a link where the command writes, or name a program in a git
// configuration, and either would otherwise run or write as root.
//
// Root stays only as the saved user ID, for the one thing that needs it: the
// helper asks the kernel who connects. A program that this process starts does not
// inherit it, and the herald user cannot attach to a process that holds it.
func actAsOwner() error {
	if os.Getuid() != 0 {
		return nil
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		return nil // not set up; the command says so itself
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
		return nil
	}
	owner, err := user.LookupId(strconv.Itoa(int(st.Uid)))
	if err != nil {
		return fmt.Errorf("looking up the owner of %s: %w", dataDir, err)
	}
	if err := become(owner); err != nil {
		return fmt.Errorf("switching from root to %s: %w", owner.Username, err)
	}
	return nil
}

func become(owner *user.User) error {
	uid, err := strconv.Atoi(owner.Uid)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(owner.Gid)
	if err != nil {
		return err
	}
	ids, err := owner.GroupIds()
	if err != nil {
		return err
	}
	groups := make([]int, len(ids))
	for i, id := range ids {
		if groups[i], err = strconv.Atoi(id); err != nil {
			return err
		}
	}
	// The owner may not be able to enter root's working directory.
	for _, path := range []*string{&dataDir, &cfgFile} {
		if *path, err = filepath.Abs(*path); err != nil {
			return err
		}
	}
	if err := os.Chdir(dataDir); err != nil {
		return err
	}
	// git and docker look for their settings there.
	os.Setenv("HOME", owner.HomeDir)
	os.Setenv("USER", owner.Username)
	os.Setenv("LOGNAME", owner.Username)
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "DOCKER_CONFIG"} {
		os.Unsetenv(name)
	}

	if err := syscall.Setgroups(groups); err != nil {
		return err
	}
	if err := syscall.Setresgid(gid, gid, gid); err != nil {
		return err
	}
	if err := syscall.Setresuid(uid, uid, 0); err != nil {
		return err
	}
	var mu sync.Mutex // the user ID belongs to the whole process
	sockhttp.Connect = func(dial func() (net.Conn, error)) (net.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		if err := syscall.Setresuid(-1, 0, -1); err != nil {
			return nil, err
		}
		conn, err := dial()
		if back := syscall.Setresuid(-1, uid, -1); back != nil {
			panic("herald cannot give up root again: " + back.Error())
		}
		return conn, err
	}
	return nil
}
