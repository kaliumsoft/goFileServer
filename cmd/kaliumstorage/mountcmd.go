package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"

	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

const mountUsage = `usage: kaliumstorage [-config file] mount <command>
  list                  id, name in the file tree, visible to, mode and path of every mount
  rescan [id|all]       read the whole tree of one mount (or all) now, picking up files added, changed or removed directly on disk or in the bucket
Without a rescan, such changes appear folder by folder as users open them.
rescan is refused while a server uses the data folder: this process does not share the server's file locks.
list works with the server stopped or running.`

func mountCmd(cfgPath string, args []string, out io.Writer) error {
	run := offline
	if len(args) > 0 && args[0] == "rescan" {
		run = stopped
	}
	return run(cfgPath, func(ctx context.Context, _ *users.Service, vs *vfs.Service) error {
		return mountRun(ctx, vs, args, out)
	})
}

func mountRun(ctx context.Context, vs *vfs.Service, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(mountUsage)
	}
	switch args[0] {
	case "list":
		ms, err := vs.Mounts(ctx)
		for _, m := range ms {
			mode := "read-write"
			if m.ReadOnly {
				mode = "read-only"
			}
			fmt.Fprintf(out, "%d\t%s\t%s\t%s\t%s\n", m.ID, m.Point, m.Scope, mode, m.Where)
		}
		return err
	case "rescan":
		if len(args) > 2 {
			return errors.New(mountUsage)
		}
		if len(args) == 1 || args[1] == "all" {
			n, err := vs.RescanAll(ctx)
			fmt.Fprintf(out, "%d folders read\n", n)
			return err
		}
		id, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return errors.New(mountUsage)
		}
		n, err := vs.RescanMount(ctx, id)
		fmt.Fprintf(out, "%d folders read\n", n)
		return err
	}
	return errors.New(mountUsage)
}
