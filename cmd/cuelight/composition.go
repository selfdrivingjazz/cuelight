package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	operator "github.com/selfdrivingjazz/cuelight/internal/client"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

func runComposition(ctx context.Context, args []string, options globalOptions, streams commandIO) int {
	if len(args) == 0 {
		return usageError(streams.stderr, "usage: cuelight composition <list|show|create|update|delete>")
	}
	flags := commandFlags("composition " + args[0])
	var filePath, ifMatch, key string
	limit := 0
	switch args[0] {
	case "list":
		flags.IntVar(&limit, "limit", 0, "maximum items (0 = all)")
	case "create", "update":
		flags.StringVar(&filePath, "file", "-", "composition JSON file, or - for stdin")
		flags.StringVar(&key, "idempotency-key", "", "idempotency key")
		if args[0] == "update" {
			flags.StringVar(&ifMatch, "if-match", "", "current composition ETag")
		}
	case "delete":
		flags.StringVar(&ifMatch, "if-match", "", "current composition ETag")
		flags.StringVar(&key, "idempotency-key", "", "idempotency key")
	case "show":
	default:
		return usageError(streams.stderr, "usage: cuelight composition <list|show|create|update|delete>")
	}
	if code := parseCommand(flags, args[1:], streams); code != exitOK {
		return code
	}
	needsID := args[0] == "show" || args[0] == "update" || args[0] == "delete"
	if (needsID && flags.NArg() != 1) || (!needsID && flags.NArg() != 0) || limit < 0 || (args[0] == "update" && ifMatch == "") {
		return usageError(streams.stderr, "use cuelight composition --help for command forms")
	}
	var input operator.CompositionInput
	if args[0] == "create" || args[0] == "update" {
		if err := readCompositionInput(filePath, streams.stdin, &input); err != nil {
			return renderFailure(streams, options.json, exitUsage, err)
		}
	}
	api, code := configuredClient(options, streams)
	if code != exitOK {
		return code
	}
	if args[0] == "list" {
		items, err := collectPages(ctx, limit, api.ListCompositionsPage)
		if err != nil {
			return renderAPIError(streams, options.json, err)
		}
		return printDocuments(streams, options.output, items, "No compositions.", "ID\tNAME\tVERSION\tCANVAS", func(item operator.Document) string {
			return fmt.Sprintf("%s\t%s\t%d\t%dx%d", documentString(item, "id"), documentString(item, "name"), documentInt64(item, "version"), documentInt64(item, "width"), documentInt64(item, "height"))
		})
	}
	var result operator.Document
	var err error
	if args[0] == "show" {
		result, err = api.GetComposition(ctx, flags.Arg(0))
	} else {
		key, err = mutationKey(key)
		if err != nil {
			return renderFailure(streams, options.json, exitIO, err)
		}
		switch args[0] {
		case "create":
			result, err = api.CreateComposition(ctx, input, key)
		case "update":
			result, err = api.UpdateComposition(ctx, flags.Arg(0), ifMatch, key, input)
		case "delete":
			err = api.DeleteComposition(ctx, flags.Arg(0), ifMatch, key)
			result = operator.Document{"id": flags.Arg(0), "deleted": true}
		}
	}
	if err != nil {
		return renderAPIError(streams, options.json, err)
	}
	if options.output == outputJSONL {
		writeJSONL(streams.stdout, result)
	} else if options.json {
		writeJSON(streams.stdout, result)
	} else {
		printDocument(streams.stdout, result)
	}
	return exitOK
}

func readCompositionInput(path string, stdin io.Reader, input *operator.CompositionInput) error {
	source := stdin
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open composition input: %w", err)
		}
		defer file.Close()
		source = file
	}
	decoder := json.NewDecoder(source)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil {
		return fmt.Errorf("read composition input: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("composition input must contain exactly one JSON object")
	}
	return nil
}

func runPlacement(ctx context.Context, args []string, options globalOptions, streams commandIO) int {
	if len(args) == 0 {
		return usageError(streams.stderr, "usage: cuelight placement <list|post|clear|token|tokens|revoke-token>")
	}
	flags := commandFlags("placement " + args[0])
	var key, zone, text, webURL, mediaID, placementID, zones, kinds, name string
	var ttl, maxTTL, expiresIn int
	var all bool
	switch args[0] {
	case "list", "tokens":
	case "post":
		flags.StringVar(&zone, "zone", "", "target zone ID")
		flags.IntVar(&ttl, "ttl", 0, "display duration in seconds (required)")
		flags.StringVar(&text, "text", "", "plain-text content")
		flags.StringVar(&webURL, "url", "", "web panel URL")
		flags.StringVar(&mediaID, "media-id", "", "library image or video ID")
		flags.StringVar(&key, "idempotency-key", "", "idempotency key")
	case "clear":
		flags.StringVar(&placementID, "id", "", "placement ID to remove")
		flags.BoolVar(&all, "all", false, "clear every temporary placement (operator only)")
		flags.StringVar(&key, "idempotency-key", "", "idempotency key")
	case "token":
		flags.StringVar(&name, "name", "Signage agent", "credential name")
		flags.StringVar(&zones, "zones", "", "comma-separated allowed zone IDs")
		flags.StringVar(&kinds, "kinds", "text", "comma-separated allowed text,web,media kinds")
		flags.IntVar(&maxTTL, "max-ttl", 120, "maximum placement duration in seconds")
		flags.IntVar(&expiresIn, "expires-in", 3600, "credential lifetime in seconds")
		flags.StringVar(&key, "idempotency-key", "", "idempotency key")
	case "revoke-token":
		flags.StringVar(&placementID, "id", "", "credential ID to revoke")
		flags.StringVar(&key, "idempotency-key", "", "idempotency key")
	default:
		return usageError(streams.stderr, "usage: cuelight placement <list|post|clear|token|tokens|revoke-token>")
	}
	if code := parseCommand(flags, args[1:], streams); code != exitOK {
		return code
	}
	if flags.NArg() != 1 {
		return usageError(streams.stderr, "exactly one NODE_ID is required")
	}
	var content release.CompositionContent
	if args[0] == "post" {
		sources := 0
		for _, value := range []string{text, webURL, mediaID} {
			if value != "" {
				sources++
			}
		}
		if zone == "" || ttl < 1 || sources != 1 {
			return usageError(streams.stderr, "placement post requires --zone, positive --ttl and exactly one of --text, --url, --media-id")
		}
		switch {
		case text != "":
			content = release.CompositionContent{Kind: "text", Text: text}
		case webURL != "":
			content = release.CompositionContent{Kind: "web", URL: webURL}
		default:
			content = release.CompositionContent{Kind: "media", MediaID: mediaID}
		}
	}
	if args[0] == "clear" && all == (placementID != "") {
		return usageError(streams.stderr, "placement clear requires exactly one of --id or --all")
	}
	if args[0] == "token" && (len(commaValues(zones)) == 0 || len(commaValues(kinds)) == 0 || maxTTL < 1 || expiresIn < 1) {
		return usageError(streams.stderr, "placement token requires --zones, nonempty --kinds and positive lifetimes")
	}
	if args[0] == "revoke-token" && placementID == "" {
		return usageError(streams.stderr, "placement revoke-token requires --id")
	}
	api, code := configuredClient(options, streams)
	if code != exitOK {
		return code
	}
	var result any
	var err error
	if args[0] == "list" {
		result, err = api.GetPlacements(ctx, flags.Arg(0))
	} else if args[0] == "tokens" {
		result, err = api.ListPlacementTokens(ctx, flags.Arg(0))
	} else {
		key, err = mutationKey(key)
		if err != nil {
			return renderFailure(streams, options.json, exitIO, err)
		}
		switch args[0] {
		case "post":
			result, err = api.PostPlacement(ctx, flags.Arg(0), zone, key, operator.PlacementInput{Content: content, TTLSeconds: ttl})
		case "clear":
			if all {
				err = api.ClearPlacements(ctx, flags.Arg(0), key)
			} else {
				err = api.DeletePlacement(ctx, flags.Arg(0), placementID, key)
			}
			result = operator.Document{"nodeId": flags.Arg(0), "cleared": true}
		case "token":
			result, err = api.CreatePlacementToken(ctx, flags.Arg(0), key, operator.PlacementTokenInput{Name: name, ZoneIDs: commaValues(zones), AllowedKinds: commaValues(kinds), MaxTTLSeconds: maxTTL, ExpiresInSeconds: expiresIn})
		case "revoke-token":
			err = api.RevokePlacementToken(ctx, flags.Arg(0), placementID, key)
			result = operator.Document{"id": placementID, "revoked": true}
		}
	}
	if err != nil {
		return renderAPIError(streams, options.json, err)
	}
	if options.output == outputJSONL {
		writeJSONL(streams.stdout, result)
	} else {
		if args[0] == "token" && !options.json {
			fmt.Fprintln(streams.stdout, "Save this restricted agent token now; it is shown only once:")
		}
		writeJSON(streams.stdout, result)
	}
	return exitOK
}

func commaValues(value string) []string {
	var result []string
	for _, part := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}
