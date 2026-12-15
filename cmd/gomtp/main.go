// Command gomtp is a small CLI for manually testing gomtp against real MTP
// hardware.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/kiltum/gomtp"
)

func usage() {
	fmt.Fprintf(os.Stderr, `usage: gomtp <command> [flags]

commands:
  devices
  storages [--device N]
  ls       [--device N] --storage S --parent H
  mkdir    [--device N] --storage S --parent H --name NAME
  put      [--device N] --storage S --parent H [--name NAME] FILE
  get      [--device N] --handle H OUTFILE
  rm       [--device N] --handle H
`)
}

func main() {
	ignoreSIGPIPE()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		if h := hint(err); h != "" {
			fmt.Fprintln(os.Stderr, h)
		}
		os.Exit(1)
	}
}

func hint(err error) string {
	switch {
	case errors.Is(err, gomtp.ErrDeviceBusy):
		return "hint: device is busy / MTP session in use. Close Finder/Explorer/OpenMTP/Android File Transfer and any other MTP client, and make sure the device USB mode is File Transfer."
	case errors.Is(err, gomtp.ErrPermission):
		return "hint: permission denied. On Linux add a udev rule for the device's USB vendor/product ID; on macOS check that another process does not own the interface."
	case errors.Is(err, gomtp.ErrDisconnected):
		return "hint: device disconnected or not open. Check the cable, unlock the device and select USB mode 'File Transfer'."
	case errors.Is(err, gomtp.ErrTimeout):
		return "hint: USB transfer timed out. Wake/unlock the device and retry."
	case errors.Is(err, gomtp.ErrNotFound):
		return "hint: object or storage not found. Check handles with 'gomtp storages' and 'gomtp ls'."
	case errors.Is(err, gomtp.ErrUnsupported):
		return "hint: operation not supported by this device or backend."
	}
	return ""
}

func deviceFlag(fs *flag.FlagSet) *int {
	return fs.Int("device", 0, "device index from 'gomtp devices'")
}

func openDevice(ctx context.Context, index int) (*gomtp.Device, error) {
	devs, err := gomtp.Enumerate(ctx)
	if err != nil {
		return nil, err
	}
	if len(devs) == 0 {
		return nil, fmt.Errorf("no MTP devices found (make sure the device is unlocked and its USB mode is File Transfer)")
	}
	if index < 0 || index >= len(devs) {
		return nil, fmt.Errorf("device index %d out of range (found %d devices)", index, len(devs))
	}
	return gomtp.Open(ctx, devs[index])
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		usage()
		return errors.New("missing command")
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "devices":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		_ = fs.Parse(args)
		devs, err := gomtp.Enumerate(ctx)
		if err != nil {
			return err
		}
		if len(devs) == 0 {
			fmt.Println("no MTP devices found")
			return nil
		}
		for i, d := range devs {
			fmt.Printf("%d: %s %s:%s %s %q serial=%q\n", i, d.ID, fmtID(d.VendorID), fmtID(d.ProductID), d.Manufacturer, d.Product, d.Serial)
		}
		return nil

	case "storages":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		deviceIdx := deviceFlag(fs)
		_ = fs.Parse(args)
		d, err := openDevice(ctx, *deviceIdx)
		if err != nil {
			return err
		}
		defer d.Close()
		storages, err := d.Storages(ctx)
		if err != nil {
			return err
		}
		for _, s := range storages {
			fmt.Printf("storage=%d name=%q free=%d max=%d\n", s.ID, s.Name, s.FreeBytes, s.MaxBytes)
		}
		return nil

	case "ls":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		deviceIdx := deviceFlag(fs)
		storage := fs.Uint("storage", 0, "storage ID")
		parent := fs.Uint("parent", 0, "parent object handle (0 = root)")
		_ = fs.Parse(args)
		d, err := openDevice(ctx, *deviceIdx)
		if err != nil {
			return err
		}
		defer d.Close()
		objs, err := d.List(ctx, uint32(*storage), uint32(*parent))
		if err != nil {
			return err
		}
		for _, o := range objs {
			kind := "f"
			if o.IsDir {
				kind = "d"
			}
			fmt.Printf("%s handle=%d size=%d name=%q\n", kind, o.Handle, o.Size, o.Name)
		}
		return nil

	case "mkdir":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		deviceIdx := deviceFlag(fs)
		storage := fs.Uint("storage", 0, "storage ID")
		parent := fs.Uint("parent", 0, "parent object handle (0 = root)")
		name := fs.String("name", "", "directory name")
		_ = fs.Parse(args)
		if *name == "" {
			return errors.New("mkdir: --name is required")
		}
		d, err := openDevice(ctx, *deviceIdx)
		if err != nil {
			return err
		}
		defer d.Close()
		obj, err := d.Mkdir(ctx, uint32(*storage), uint32(*parent), *name)
		if err != nil {
			return err
		}
		fmt.Printf("created directory handle=%d name=%q\n", obj.Handle, obj.Name)
		return nil

	case "put":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		deviceIdx := deviceFlag(fs)
		storage := fs.Uint("storage", 0, "storage ID")
		parent := fs.Uint("parent", 0, "parent object handle (0 = root)")
		name := fs.String("name", "", "remote file name (default: local base name)")
		_ = fs.Parse(args)
		if fs.NArg() != 1 {
			return errors.New("put: exactly one local file argument is required")
		}
		local := fs.Arg(0)
		remoteName := *name
		if remoteName == "" {
			remoteName = filepath.Base(local)
		}
		f, err := os.Open(local)
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		d, err := openDevice(ctx, *deviceIdx)
		if err != nil {
			return err
		}
		defer d.Close()
		obj, err := d.Upload(ctx, uint32(*storage), uint32(*parent), remoteName, f, st.Size())
		if err != nil {
			return err
		}
		fmt.Printf("uploaded handle=%d size=%d name=%q\n", obj.Handle, obj.Size, obj.Name)
		return nil

	case "get":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		deviceIdx := deviceFlag(fs)
		handle := fs.Uint("handle", 0, "object handle")
		_ = fs.Parse(args)
		if fs.NArg() != 1 {
			return errors.New("get: exactly one output file argument is required")
		}
		out := fs.Arg(0)
		d, err := openDevice(ctx, *deviceIdx)
		if err != nil {
			return err
		}
		defer d.Close()
		if err := d.DownloadPath(ctx, uint32(*handle), out); err != nil {
			return err
		}
		st, err := os.Stat(out)
		if err != nil {
			return err
		}
		fmt.Printf("downloaded handle=%d size=%d out=%q\n", *handle, st.Size(), out)
		return nil

	case "rm":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		deviceIdx := deviceFlag(fs)
		handle := fs.Uint("handle", 0, "object handle")
		_ = fs.Parse(args)
		d, err := openDevice(ctx, *deviceIdx)
		if err != nil {
			return err
		}
		defer d.Close()
		if err := d.Delete(ctx, uint32(*handle)); err != nil {
			return err
		}
		fmt.Printf("deleted handle=%d\n", *handle)
		return nil

	default:
		usage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func fmtID(id uint16) string { return fmt.Sprintf("%04x", id) }
