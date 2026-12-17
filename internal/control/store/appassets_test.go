package store

import (
	"slices"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
)

func TestAppAssetUniqueByteBudget(t *testing.T) {
	// Nomination order breaks ties. A second ID for the first digest still
	// fits when the two highest priorities have used the entire byte budget.
	first := appassets.Asset{ID: "first", SHA256: "a", Bytes: 512 << 20}
	second := appassets.Asset{ID: "second", SHA256: "b", Bytes: 512 << 20, Priority: 1}
	alias := appassets.Asset{ID: "alias", SHA256: "a", Bytes: 512 << 20, Priority: 2}
	over := appassets.Asset{ID: "over", SHA256: "c", Bytes: 1, Priority: 1}
	files := []appassets.Asset{alias, second, over, first}
	if got := budgetAssets(files); !slices.Equal(got, []appassets.Asset{first, second, alias}) {
		t.Fatalf("wrong priority, tie-break or digest accounting: %+v", got)
	}
}
