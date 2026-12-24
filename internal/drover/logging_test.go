package drover

import (
	"context"
	"errors"
	"log/slog"
	"testing"
)

type captureHandler struct{ records *[]slog.Record }

func (captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h captureHandler) Handle(_ context.Context, r slog.Record) error {
	*h.records = append(*h.records, r)
	return nil
}
func (h captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h captureHandler) WithGroup(string) slog.Handler      { return h }

func TestJournalHandler(t *testing.T) {
	var got []slog.Record
	l := slog.New(newJournalHandler(captureHandler{&got}))
	l.Error("refresh", "err", errors.New("a\nb"))
	l.Info("hi")
	if len(got) != 2 {
		t.Fatalf("got %d records", len(got))
	}
	if want := `refresh: err="a\nb"`; got[0].Message != want || got[0].Level != slog.LevelError || got[0].NumAttrs() != 1 {
		t.Fatalf("got %q level %v attrs %d, want %q", got[0].Message, got[0].Level, got[0].NumAttrs(), want)
	}
	if got[1].Message != "hi" {
		t.Fatalf("got %q, want hi", got[1].Message)
	}
}

func TestJournalKey(t *testing.T) {
	if got := journalKey(nil, slog.String("err-x.y", "")).Key; got != "ERR_X_Y" {
		t.Fatalf("got %q", got)
	}
}
