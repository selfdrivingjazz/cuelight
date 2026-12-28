package main

import (
	"context"
	"fmt"
	"strings"

	operator "github.com/selfdrivingjazz/cuelight/internal/client"
)

func runAppAssets(ctx context.Context, args []string, options globalOptions, streams commandIO) int {
	const usage = "usage: cuelight app-assets <grant|list|revoke>"
	if len(args) == 0 {
		return usageError(streams.stderr, usage)
	}
	var scope operator.AppAssetScope
	flags := commandFlags("app-assets " + args[0])
	var ids string
	switch args[0] {
	case "grant":
		flags.StringVar(&scope.AppMediaID, "app-media-id", "", "app-access web media ID")
		flags.StringVar(&scope.AppOrigin, "app-origin", "", "app origin, e.g. https://app.example")
		flags.StringVar(&scope.DeploymentID, "deployment-id", "", "app deployment UUID")
		flags.StringVar(&ids, "media-ids", "", "comma-separated file media IDs")
		flags.BoolVar(&scope.ReadyFiles, "ready-files", false, "include current and future ready file media readable by this app")
	case "list", "revoke":
	default:
		return usageError(streams.stderr, usage)
	}
	if code := parseCommand(flags, args[1:], streams); code != exitOK {
		return code
	}
	if args[0] == "revoke" && flags.NArg() != 1 || args[0] != "revoke" && flags.NArg() != 0 || args[0] == "grant" && (scope.AppMediaID == "" || scope.AppOrigin == "" || scope.DeploymentID == "" || (ids != "") == scope.ReadyFiles) {
		writeCommandUsage(streams.stderr, "app-assets")
		return exitUsage
	}
	api, code := configuredClient(options, streams)
	if code != exitOK {
		return code
	}
	switch args[0] {
	case "grant":
		if ids != "" {
			scope.MediaIDs = strings.Split(ids, ",")
			for i, id := range scope.MediaIDs {
				scope.MediaIDs[i] = strings.TrimSpace(id)
			}
		}
		token, err := api.CreateAppAssetGrant(ctx, scope)
		if err != nil {
			return renderAPIError(streams, options.json, err)
		}
		switch options.output {
		case outputJSONL:
			writeJSONL(streams.stdout, token)
		case outputJSON:
			writeJSON(streams.stdout, token)
		default:
			fmt.Fprintf(streams.stdout, "Grant: %s\nDeployment: %s\nToken: %s\n", token.ID, token.DeploymentID, token.Token)
		}
	case "list":
		items, err := api.ListAppAssetGrants(ctx)
		if err != nil {
			return renderAPIError(streams, options.json, err)
		}
		switch {
		case options.output == outputJSONL:
			for _, item := range items {
				writeJSONL(streams.stdout, item)
			}
		case options.json:
			writeJSON(streams.stdout, map[string]any{"items": items})
		case len(items) == 0:
			fmt.Fprintln(streams.stdout, "No app asset grants.")
		default:
			fmt.Fprintln(streams.stdout, "GRANT\tAPP MEDIA\tORIGIN\tDEPLOYMENT\tFILES")
			for _, item := range items {
				files := strings.Join(item.MediaIDs, ",")
				if item.ReadyFiles {
					files = "All ready files"
				}
				fmt.Fprintf(streams.stdout, "%s\t%s\t%s\t%s\t%s\n", item.ID, item.AppMediaID, item.AppOrigin, item.DeploymentID, files)
			}
		}
	case "revoke":
		id := flags.Arg(0)
		if err := api.RevokeAppAssetGrant(ctx, id); err != nil {
			return renderAPIError(streams, options.json, err)
		}
		if options.json {
			writeJSONL(streams.stdout, map[string]string{"revoked": id})
		} else {
			fmt.Fprintln(streams.stdout, "Revoked app asset grant", id)
		}
	}
	return exitOK
}
