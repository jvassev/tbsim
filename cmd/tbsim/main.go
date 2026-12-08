// tbsim stands in for a Garage data disk of any size. The tree is in SQLite
// and a block's bytes are made from its seed as they are read, so a disk of a
// hundred terabytes costs a few gigabytes of rows. See README.md.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/jvassev/tbsim/internal/size"
	"github.com/jvassev/tbsim/internal/store"
	"github.com/jvassev/tbsim/internal/tbfs"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "tbsim: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	db := flag.String("db", "", "the SQLite file holding the tree (required)")
	mount := flag.String("mount", "", "where to mount it (required)")
	capacity := flag.String("capacity", "100T", "the size statfs reports")
	blockSize := flag.String("block-size", "4MiB", "Garage's block_size; it sizes the entry count df -i reports, not a block")
	speed := flag.Float64("speed", 0, "the mount's speed in MiB/s, reads and writes together; 0 for no limit")
	syncMode := flag.String("sqlite-sync", "off", "SQLite's synchronous: off, normal or full")
	allowOther := flag.Bool("allow-other", false, "let other users reach the mount")
	rescan := flag.Bool("rescan", false, "count the tree's bytes and entries again before mounting, in case the counters drifted")
	debug := flag.Bool("debug", false, "log every FUSE call")
	flag.Parse()

	if *db == "" || *mount == "" {
		flag.Usage()
		return errors.New("-db and -mount are required")
	}

	capacityBytes, err := size.Parse(*capacity)
	if err != nil {
		return fmt.Errorf("-capacity: %w", err)
	}
	blockSizeBytes, err := size.Parse(*blockSize)
	if err != nil {
		return fmt.Errorf("-block-size: %w", err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	// The largest single request the kernel will send, which the throttle has
	// to be able to pass in one go however slow it is.
	const maxWrite = 1 << 20

	// 0 is no limit, and then there is no hook at all: nothing stands between
	// Garage and the generator.
	var hook tbfs.Hook
	if *speed > 0 {
		hook, err = tbfs.NewThrottle(*speed*(1<<20), maxWrite)
		if err != nil {
			return fmt.Errorf("-speed: %w", err)
		}
	}

	tree, err := store.Open(*db, store.Options{Sync: *syncMode})
	if err != nil {
		return err
	}
	defer tree.Close()

	// The counters df reads are kept by triggers, so they only drift if a tree
	// was changed by something else. One pass over every row puts them right;
	// on a full tree it is minutes.
	if *rescan {
		log.Info("rescanning")
		if err := tree.Rescan(); err != nil {
			return err
		}
	}

	filesystem, err := tbfs.New(tbfs.Config{
		Store:     tree,
		Capacity:  capacityBytes,
		BlockSize: blockSizeBytes,
		Hook:      hook,
		Log:       log,
	})
	if err != nil {
		return err
	}

	// Nothing changes the tree but tbsim, so the kernel may hold on to what it
	// has been told for a while.
	ttl := time.Hour

	server, err := fs.Mount(*mount, filesystem.Root(), &fs.Options{
		AttrTimeout:  &ttl,
		EntryTimeout: &ttl,
		MountOptions: fuse.MountOptions{
			FsName:        *db,
			Name:          "tbsim",
			AllowOther:    *allowOther,
			Debug:         *debug,
			DisableXAttrs: true,
			MaxWrite:      maxWrite,
		},
	})
	if err != nil {
		return fmt.Errorf("mount %s: %w", *mount, err)
	}

	usage, err := tree.Usage()
	if err != nil {
		return err
	}
	log.Info("mounted",
		"mount", *mount,
		"db", *db,
		"rows", usage.Files,
		"inodes", filesystem.Inodes(),
		"capacity", capacityBytes,
		"block-size", blockSizeBytes,
		"speed-mib-per-second", *speed,
	)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		log.Info("unmounting")
		if err := server.Unmount(); err != nil {
			log.Error("unmount", "err", err)
		}
	}()

	server.Wait()

	log.Info("done", "files-kept-for-real", filesystem.Kept())
	return nil
}
