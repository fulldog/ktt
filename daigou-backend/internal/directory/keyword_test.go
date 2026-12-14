package directory

import (
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
)

func TestProductKeywordAndFilters(t *testing.T) {
	s, db := setup(t)
	insert(t, db,
		&[]catalog.Zone{{ID: 1, Enabled: true}, {ID: 2, Enabled: true}, {ID: 3}},
		&[]catalog.Product{
			{ID: 1, Name: "鲜苹果", ZoneID: 1, CategoryID: 1, Published: true},
			{ID: 2, Name: "苹果汁100%_ABC", ZoneID: 1, CategoryID: 1, Published: true},
			{ID: 3, Name: "苹果", ZoneID: 1, CategoryID: 1},
			{ID: 4, Name: "苹果", ZoneID: 3, CategoryID: 1, Published: true},
			{ID: 5, Name: "苹果", ZoneID: 1, CategoryID: 1, Published: true},
			{ID: 6, Name: "梨", Content: "苹果", ZoneID: 1, CategoryID: 1, Published: true},
			{ID: 7, Name: "苹果", ZoneID: 1, CategoryID: 2, Published: true},
			{ID: 8, Name: "苹果", ZoneID: 2, CategoryID: 1, Published: true},
			{ID: 9, Name: "苹果", ZoneID: 1, CategoryID: 1, Published: true},
		},
		&[]catalog.ProductTag{
			{ProductID: 1, TagID: 1}, {ProductID: 2, TagID: 1}, {ProductID: 6, TagID: 1},
			{ProductID: 7, TagID: 1}, {ProductID: 8, TagID: 1}, {ProductID: 9, TagID: 2},
		},
	)
	if err := db.Delete(&catalog.Product{}, 5).Error; err != nil {
		t.Fatal(err)
	}
	const filters = "&zone_id=1&category_id=1&tag_id=1&page_size=1"
	for _, tc := range []struct {
		keyword, extra string
		total          int64
		want           []uint64
	}{
		{" 苹果 ", "", 5, []uint64{1, 2, 7, 8, 9}},
		{"苹果", filters, 2, []uint64{1}},
		{"苹果", filters + "&page=2", 2, []uint64{2}},
		{"%_", "", 1, []uint64{2}},
		{"abc", "", 1, []uint64{2}},
		{"香蕉", "", 0, []uint64{}},
	} {
		query := "keyword=" + url.QueryEscape(tc.keyword) + tc.extra
		t.Run(query, func(t *testing.T) {
			cards := list[ProductCard](t, db, s.Products, query, tc.total)
			got := make([]uint64, len(cards))
			for i, card := range cards {
				got[i] = card.ID
			}
			if cards == nil || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	if _, err := invoke(db, s.Products, "", "keyword="+strings.Repeat("字", 129), ""); !errors.Is(err, catalog.ErrInvalid) {
		t.Fatalf("invalid keyword error: %v", err)
	}
}
