package commands

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

func ModerationCommand(command string, args []string) error {
	history := command == "history"
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	raw := fs.Bool("json", false, "Output JSON for scripts")
	var before int64
	if history {
		fs.Int64Var(&before, "before", 0, "Continue from the previous page's nextBefore cursor")
	}
	fs.Usage = func() {
		if history {
			fmt.Fprintln(fs.Output(), "Usage: mcp-publisher history [--json] [--before cursor] <server>")
		} else {
			fmt.Fprintln(fs.Output(), "Usage: mcp-publisher revalidate [--json] <server> <version>\nRequest a review after fixing a held version. Preview only. No listing will change.")
		}
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if before < 0 || (history && fs.NArg() != 1) || (!history && (fs.NArg() != 2 || fs.Arg(1) == "")) || fs.Arg(0) == "" {
		fs.Usage()
		return errors.New("invalid moderation arguments")
	}
	path, err := tokenFilePath()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return notAuthenticatedError()
	}
	if err != nil {
		return err
	}
	var saved map[string]string
	if err = json.Unmarshal(data, &saved); err != nil {
		return errors.New("invalid login data")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	return moderationRequest(ctx, os.Stdout, saved, fs.Arg(0), fs.Arg(1), before, *raw)
}

func moderationRequest(ctx context.Context, out io.Writer, saved map[string]string, name, version string, before int64, raw bool) error {
	registry := saved["registry"]
	if registry == "" {
		registry = DefaultRegistryURL
	}
	token, err := publishToken(ctx, saved, registry)
	if err != nil {
		return err
	}
	base := strings.TrimRight(registry, "/") + "/v0/publisher/servers/" + url.PathEscape(name)
	method, endpoint := http.MethodGet, base+"/moderation"
	if version != "" {
		method, endpoint = http.MethodPost, base+"/versions/"+url.PathEscape(version)+"/revalidate"
	} else if before != 0 {
		endpoint += fmt.Sprintf("?before=%d", before)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := publishClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		var problem publishError
		if dec.Decode(&problem) != nil || problem.Detail == "" {
			return fmt.Errorf("registry returned HTTP %d", resp.StatusCode)
		}
		return errors.New(singleLine(problem.Detail))
	}
	var page apiv0.PublisherHistory
	var event apiv0.PublisherEvent
	var result any = &page
	if version != "" {
		result = &event
	}
	if err = dec.Decode(result); err != nil {
		return err
	}
	if raw {
		return json.NewEncoder(out).Encode(result)
	}
	if version != "" {
		page.Events = []apiv0.PublisherEvent{event}
	}
	return printModeration(out, name, page)
}

func printModeration(out io.Writer, name string, page apiv0.PublisherHistory) error {
	if len(page.Events) == 0 {
		fmt.Fprintln(out, "No moderation events on this page.")
	}
	for _, e := range page.Events {
		fmt.Fprintf(out, "%s  %s@%s  %s", e.At.UTC().Format(time.RFC3339), singleLine(name), singleLine(e.Version), singleLine(e.Action))
		if e.Status != "" {
			fmt.Fprintf(out, " (%s)", singleLine(e.Status))
		}
		if e.Revalidation != nil {
			fmt.Fprintf(out, " (preview, %s)", singleLine(e.Revalidation.State))
		}
		fmt.Fprintf(out, "\n  %s\n", singleLine(e.Reason))
		if e.Message != "" {
			fmt.Fprintf(out, "  %s\n", singleLine(e.Message))
		}
		for _, change := range []struct {
			label string
			items []string
		}{{"Affected", e.Affected}, {"Removed", e.Removed}, {"Added", e.Added}} {
			for _, item := range change.items {
				fmt.Fprintf(out, "  %s %s\n", change.label, singleLine(item))
			}
		}
		fmt.Fprintf(out, "  %s\n", singleLine(e.NextStep))
	}
	if page.NextBefore != 0 {
		fmt.Fprintf(out, "Continue with --before %d\n", page.NextBefore)
	}
	return nil
}
