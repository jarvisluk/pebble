package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// --- cache ---

func runCacheCmd(ctx context.Context, args []string, cwd string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: pebble cache <list|probe|cancel|delete> [flags]")
	}
	action := args[0]
	rest := args[1:]
	var co connOpts

	switch action {
	case "list":
		fs := newSubFlagSet("cache list", stderr, &co)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		c := resolveClient(co, cwd)
		body, err := c.DoJSON(ctx, http.MethodGet, "/api/cache-windows", nil)
		if err != nil {
			return err
		}
		return writeJSONOut(stdout, body)

	case "probe":
		if err := rejectComputerUseRole("cache probe"); err != nil {
			return err
		}
		fs := newSubFlagSet("cache probe", stderr, &co)
		harnessKind := fs.String("harness", "", "target harness ID")
		provider := fs.String("provider", "", "optional upstream provider override")
		model := fs.String("model", "", "optional model ID")
		botID := fs.String("bot", "", "optional bot ID to inherit harness/model/env from")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		hVal := strings.TrimSpace(*harnessKind)
		bVal := strings.TrimSpace(*botID)
		if hVal == "" && bVal == "" {
			return errors.New("--harness or --bot is required")
		}
		payload := map[string]any{}
		if hVal != "" {
			payload["harness"] = hVal
		}
		if pVal := strings.TrimSpace(*provider); pVal != "" {
			payload["provider"] = pVal
		}
		if mVal := strings.TrimSpace(*model); mVal != "" {
			payload["model"] = mVal
		}
		if bVal != "" {
			payload["botId"] = bVal
		}
		c := resolveClient(co, cwd)
		body, err := c.DoJSON(ctx, http.MethodPost, "/api/cache-windows/probe", payload)
		if err != nil {
			return err
		}
		return writeJSONOut(stdout, body)

	case "cancel":
		if err := rejectComputerUseRole("cache cancel"); err != nil {
			return err
		}
		fs := newSubFlagSet("cache cancel", stderr, &co)
		profileFlag := fs.String("profile", "", "canonical profileKey")
		var positionalKey string
		flagArgs := rest
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			positionalKey = rest[0]
			flagArgs = rest[1:]
		}
		if err := fs.Parse(flagArgs); err != nil {
			return err
		}
		key := strings.TrimSpace(*profileFlag)
		if key == "" {
			key = strings.TrimSpace(positionalKey)
		}
		if key == "" && fs.NArg() > 0 {
			key = strings.TrimSpace(fs.Arg(0))
		}
		if key == "" {
			return errors.New("usage: pebble cache cancel <profileKey>")
		}
		c := resolveClient(co, cwd)
		body, err := c.DoJSON(ctx, http.MethodPost, "/api/cache-windows/probe/cancel", map[string]any{
			"profileKey": key,
		})
		if err != nil {
			return err
		}
		return writeJSONOut(stdout, body)

	case "delete":
		if err := rejectComputerUseRole("cache delete"); err != nil {
			return err
		}
		fs := newSubFlagSet("cache delete", stderr, &co)
		profileFlag := fs.String("profile", "", "canonical profileKey")
		var positionalKey string
		flagArgs := rest
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			positionalKey = rest[0]
			flagArgs = rest[1:]
		}
		if err := fs.Parse(flagArgs); err != nil {
			return err
		}
		key := strings.TrimSpace(*profileFlag)
		if key == "" {
			key = strings.TrimSpace(positionalKey)
		}
		if key == "" && fs.NArg() > 0 {
			key = strings.TrimSpace(fs.Arg(0))
		}
		if key == "" {
			return errors.New("usage: pebble cache delete <profileKey>")
		}
		c := resolveClient(co, cwd)
		body, err := c.DoJSON(ctx, http.MethodPost, "/api/cache-windows/profile/delete", map[string]any{
			"profileKey": key,
		})
		if err != nil {
			return err
		}
		return writeJSONOut(stdout, body)

	default:
		return fmt.Errorf("unknown cache action %q (expected list|probe|cancel|delete)", action)
	}
}
