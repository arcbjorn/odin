package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/arcbjorn/odin/profile"
	"github.com/arcbjorn/odin/transcript"
)

// cmdTranscript prints what was said through the gateway — the operator's
// way to see what a job actually sent, or to find what the user said about
// something, without a model call.
func cmdTranscript(args []string) error {
	fs := flag.NewFlagSet("transcript", flag.ExitOnError)
	common := bindCommon(fs)
	since := fs.String("since", "7d", "how far back: 12h, 7d, 4w")
	search := fs.String("search", "", "words that must all appear")
	limit := fs.Int("limit", 50, "max messages")
	chat := fs.Int64("chat", 0, "chat id (default: every allowed chat)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	window, err := parseWindow(*since)
	if err != nil {
		return err
	}

	p, err := profile.Load(common.root, common.profile)
	if err != nil {
		return err
	}
	loc, err := p.Location()
	if err != nil {
		return err
	}
	store, err := transcript.Open(filepath.Join(p.StateDir, "transcript.sqlite"), loc)
	if err != nil {
		return err
	}
	defer store.Close()

	ctx := context.Background()
	from := time.Now().Add(-window)
	var entries []transcript.Entry
	if strings.TrimSpace(*search) != "" {
		entries, err = store.Search(ctx, *search, from, *limit)
		// Newest first from search; print oldest first like a log.
		for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
			entries[i], entries[j] = entries[j], entries[i]
		}
	} else {
		chats := []int64{*chat}
		if *chat == 0 {
			chats = p.Config.Telegram.AllowedUsers
		}
		for _, id := range chats {
			part, perr := store.Recent(ctx, id, from, *limit)
			if perr != nil {
				return perr
			}
			entries = append(entries, part...)
		}
	}
	if err != nil {
		return err
	}
	fmt.Print(store.Format(entries, 0))
	return nil
}

// parseWindow reads "12h", "7d", "4w".
func parseWindow(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("--since is required")
	}
	unit := s[len(s)-1]
	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid --since %q (want e.g. 12h, 7d, 4w)", s)
	}
	switch unit {
	case 'h':
		return time.Duration(n) * time.Hour, nil
	case 'd':
		return time.Duration(n) * 24 * time.Hour, nil
	case 'w':
		return time.Duration(n) * 7 * 24 * time.Hour, nil
	}
	return 0, fmt.Errorf("invalid --since %q (want e.g. 12h, 7d, 4w)", s)
}
