package drover

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func terminalCLI(args []string, dir string, in, out *os.File) error {
	fd, outFD := int(in.Fd()), int(out.Fd())
	if !term.IsTerminal(fd) || !term.IsTerminal(outFD) {
		return errors.New("terminal requires a TTY on stdin and stdout")
	}
	cols, rows, err := term.GetSize(outFD)
	if err != nil {
		return err
	}
	settings := terminalSettings{Rows: uint(rows), Cols: uint(cols), Term: os.Getenv("TERM")}
	if !settings.valid() {
		return errors.New("invalid terminal size")
	}
	old, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, old)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	input := make(chan terminalFrame, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		readTerminalInput(ctx, fd, outFD, settings, input)
	}()
	err = dispatch(args, dir, &terminalClient{Writer: out, ctx: ctx, settings: settings, input: input})
	detached := ctx.Err() != nil
	cancel()
	<-done
	if detached {
		return nil
	}
	return err
}

// Polling the terminal descriptor makes input cancellable without leaving a
// goroutine blocked on stdin after the shell exits.
func readTerminalInput(ctx context.Context, fd, outFD int, size terminalSettings, input chan<- terminalFrame) {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	buf := make([]byte, 4096)
	send := func(f terminalFrame) bool {
		select {
		case input <- f:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for ctx.Err() == nil {
		cols, rows, err := term.GetSize(outFD)
		if err == nil && (uint(cols) != size.Cols || uint(rows) != size.Rows) {
			size.Cols, size.Rows = uint(cols), uint(rows)
			if size.valid() {
				updated := size
				if !send(terminalFrame{Resize: &updated}) {
					return
				}
			}
		}
		n, err := unix.Poll(poll, 100)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		if poll[0].Revents&unix.POLLIN == 0 {
			return
		}
		count, err := unix.Read(fd, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || count == 0 {
			return
		}
		// Ctrl+] detaches locally. Ctrl+C and all other control keys reach the shell.
		if slices.Contains(buf[:count], 0x1d) {
			return
		}
		if !send(terminalFrame{Data: append([]byte(nil), buf[:count]...)}) {
			return
		}
	}
}
