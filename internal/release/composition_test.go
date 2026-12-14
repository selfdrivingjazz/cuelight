package release

import (
	"crypto/ed25519"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

const compositionMediaDigest = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

func compositionPayload() PayloadV1 {
	unmuted := false
	return PayloadV1{
		SchemaVersion:          SchemaVersion,
		MinimumProtocolVersion: ProtocolV1,
		Presentation: Presentation{Kind: PresentationComposition, Composition: &CompositionPresentation{
			ID: "comp-1", Width: 1920, Height: 1080,
			Layers: []CompositionLayer{
				{ID: "base", Name: "Skylight", Width: 1920, Height: 1080, Content: &CompositionContent{Kind: CompositionContentWeb, URL: "https://skylight.example/stream"}},
				{ID: "ticker", Name: "Ticker", Y: 980, Width: 1920, Height: 100, ZIndex: 2, AllowPlacements: true, AllowedKinds: []CompositionContentKind{CompositionContentText, CompositionContentText, CompositionContentMedia}, MaxTTLSeconds: 600,
					Content: &CompositionContent{Kind: CompositionContentText, Text: "<b>not html</b>\nline two", Color: "#ffffff", Background: "rgba(0, 0, 0, 0.6)", FontSize: 40}},
				{ID: "logo", Name: "Logo", X: 1700, Y: 20, Width: 200, Height: 200, ZIndex: 3, Content: &CompositionContent{Kind: CompositionContentMedia, MediaID: "media-1", ArtifactDigest: compositionMediaDigest, MediaType: "video/mp4", Muted: &unmuted}},
			},
		}},
		Artifacts:        []Artifact{{Digest: compositionMediaDigest, Size: 10, MediaType: "video/mp4"}},
		RequiredFeatures: []string{FeatureComposition},
	}
}

func TestCompositionReleaseSignsAndVerifiesCanonically(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := Sign("release-1", "key-1", compositionPayload(), private)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	var decoded EnvelopeV1
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := Verify(decoded, "key-1", public, ProtocolV1); err != nil {
		t.Fatalf("round-tripped composition release rejected: %v", err)
	}
	composition, ok := decoded.Payload.CompositionPlayback()
	if !ok || len(composition.Layers) != 3 {
		t.Fatalf("CompositionPlayback() = %v %v", composition, ok)
	}
	ticker, _ := composition.Layer("ticker")
	if strings.Join([]string{string(ticker.AllowedKinds[0]), string(ticker.AllowedKinds[1])}, ",") != "media,text" || len(ticker.AllowedKinds) != 2 {
		t.Fatalf("allowedKinds not canonical: %v", ticker.AllowedKinds)
	}
	if logo, _ := composition.Layer("logo"); logo.Content.IsMuted() {
		t.Fatal("explicit unmuted media lost")
	}
	if base, _ := composition.Layer("base"); !base.Content.IsMuted() {
		t.Fatal("omitted muted must default to true")
	}
	if !decoded.Payload.AllowsDeliveryMode("stream") || !decoded.Payload.AllowsDeliveryMode("cache_then_play") {
		t.Fatal("composition must allow both delivery modes")
	}

	// Any tampering with a layer breaks the signature.
	decoded.Payload.Presentation.Composition.Layers[1].Content.Text = "tampered"
	if err := Verify(decoded, "key-1", public, ProtocolV1); err == nil {
		t.Fatal("tampered composition verified")
	}
}

func TestCompositionReleaseRejectsInvalidPayloads(t *testing.T) {
	cases := map[string]func(*PayloadV1){
		"missing feature": func(p *PayloadV1) { p.RequiredFeatures = []string{"web"} },
		"legacy schema":   func(p *PayloadV1) { p.SchemaVersion = LegacySchemaVersion },
		"extra artifact": func(p *PayloadV1) {
			p.Artifacts = append(p.Artifacts, Artifact{Digest: strings.Repeat("e", 64), Size: 1, MediaType: "image/png"})
		},
		"missing artifact":       func(p *PayloadV1) { p.Artifacts = nil },
		"artifact type mismatch": func(p *PayloadV1) { p.Artifacts[0].MediaType = "image/png" },
		"duplicate layer id":     func(p *PayloadV1) { p.Presentation.Composition.Layers[1].ID = "base" },
		"unsafe layer id":        func(p *PayloadV1) { p.Presentation.Composition.Layers[1].ID = "../x" },
		"layer outside canvas":   func(p *PayloadV1) { p.Presentation.Composition.Layers[1].Y = 1000 },
		"nan geometry":           func(p *PayloadV1) { p.Presentation.Composition.Layers[1].X = math.NaN() },
		"zero size":              func(p *PayloadV1) { p.Presentation.Composition.Layers[1].Height = 0 },
		"canvas too large":       func(p *PayloadV1) { p.Presentation.Composition.Width = 7681 },
		"no layers":              func(p *PayloadV1) { p.Presentation.Composition.Layers = nil },
		"css url background": func(p *PayloadV1) {
			p.Presentation.Composition.Layers[1].Content.Background = "url(https://evil.example/x.png)"
		},
		"rgb channel overflow":    func(p *PayloadV1) { p.Presentation.Composition.Layers[1].Content.Color = "rgb(256,0,0)" },
		"font size":               func(p *PayloadV1) { p.Presentation.Composition.Layers[1].Content.FontSize = 1000 },
		"control text":            func(p *PayloadV1) { p.Presentation.Composition.Layers[1].Content.Text = "a\x00b" },
		"text with url":           func(p *PayloadV1) { p.Presentation.Composition.Layers[1].Content.URL = "https://example.com" },
		"web userinfo":            func(p *PayloadV1) { p.Presentation.Composition.Layers[0].Content.URL = "https://u:p@example.com" },
		"unresolved media":        func(p *PayloadV1) { p.Presentation.Composition.Layers[2].Content.ArtifactDigest = "" },
		"placements without ttl":  func(p *PayloadV1) { p.Presentation.Composition.Layers[1].MaxTTLSeconds = 0 },
		"placements without kind": func(p *PayloadV1) { p.Presentation.Composition.Layers[1].AllowedKinds = nil },
		"unknown kind": func(p *PayloadV1) {
			p.Presentation.Composition.Layers[0].AllowedKinds = []CompositionContentKind{"html"}
		},
		"two variants": func(p *PayloadV1) { p.Presentation.Web = &WebPresentation{URL: "https://example.com"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			payload := compositionPayload()
			mutate(&payload)
			if _, _, err := Digest(payload); err == nil {
				t.Fatal("invalid composition accepted")
			}
		})
	}
}

func TestCompositionReleaseWithoutMediaHasNoArtifacts(t *testing.T) {
	payload := compositionPayload()
	payload.Presentation.Composition.Layers = payload.Presentation.Composition.Layers[:2]
	payload.Artifacts = nil
	if _, _, err := Digest(payload); err != nil {
		t.Fatalf("text/web composition rejected: %v", err)
	}
}

func TestCompositionAuthoringAndPlacementValidation(t *testing.T) {
	authoring := []CompositionLayer{{ID: "zone", Name: "Zone", Width: 10, Height: 10, Content: &CompositionContent{Kind: CompositionContentMedia, MediaID: "media-1"}}}
	if err := ValidateCompositionLayers(10, 10, authoring, false); err != nil {
		t.Fatalf("authoring media by mediaId rejected: %v", err)
	}
	if err := ValidateCompositionLayers(10, 10, authoring, true); err == nil {
		t.Fatal("unresolved media accepted as published content")
	}
	zone := CompositionLayer{ID: "zone", AllowPlacements: true, AllowedKinds: []CompositionContentKind{CompositionContentText}, MaxTTLSeconds: 60}
	text := CompositionContent{Kind: CompositionContentText, Text: "hi"}
	if err := ValidateCompositionPlacement(zone, text, 60); err != nil {
		t.Fatalf("valid placement rejected: %v", err)
	}
	for name, check := range map[string]error{
		"ttl over zone max": ValidateCompositionPlacement(zone, text, 61),
		"zero ttl":          ValidateCompositionPlacement(zone, text, 0),
		"kind not allowed":  ValidateCompositionPlacement(zone, CompositionContent{Kind: CompositionContentWeb, URL: "https://example.com"}, 10),
		"closed zone":       ValidateCompositionPlacement(CompositionLayer{ID: "zone"}, text, 10),
	} {
		if check == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}
