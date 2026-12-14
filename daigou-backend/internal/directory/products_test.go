package directory

import (
	"slices"
	"testing"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

func TestProductsVisibilityAndFilters(t *testing.T) {
	s, db := setup(t)
	insert(t, db,
		&[]catalog.Zone{{ID: 1, Enabled: true}, {ID: 2, Enabled: true}, {ID: 3}},
		&[]catalog.Product{
			{ID: 1, ZoneID: 1, CategoryID: 1, Published: true},
			{ID: 2, ZoneID: 2, CategoryID: 1, Published: true},
			{ID: 3, ZoneID: 1, CategoryID: 2, Published: true},
			{ID: 4, ZoneID: 1, CategoryID: 1, Published: false},
			{ID: 5, ZoneID: 3, CategoryID: 1, Published: true},
			{ID: 6, ZoneID: 1, CategoryID: 1, Published: true},
			{ID: 7, ZoneID: 1, CategoryID: 1, Published: true},
		},
		&[]catalog.ProductTag{
			{ProductID: 1, TagID: 1}, {ProductID: 1, TagID: 2}, {ProductID: 2, TagID: 1},
			{ProductID: 3, TagID: 1}, {ProductID: 4, TagID: 1}, {ProductID: 5, TagID: 1},
			{ProductID: 6, TagID: 1}, {ProductID: 7, TagID: 2},
		},
	)
	if err := db.Delete(&catalog.Product{}, 6).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, query string
		total       int64
		want        []uint64
	}{
		{"first page", "page_size=2", 4, []uint64{1, 2}},
		{"second page", "page_size=2&page=2", 4, []uint64{3, 7}},
		{"past last", "page_size=2&page=3", 4, []uint64{}},
		{"zone one", "zone_id=1", 3, []uint64{1, 3, 7}},
		{"zone two", "zone_id=2", 1, []uint64{2}},
		{"disabled zone", "zone_id=3", 0, []uint64{}},
		{"category", "category_id=1", 3, []uint64{1, 2, 7}},
		{"tag", "tag_id=1", 3, []uint64{1, 2, 3}},
		{"intersection", "zone_id=1&category_id=1&tag_id=1", 1, []uint64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cards := list[ProductCard](t, db, s.Products, tc.query, tc.total)
			got := make([]uint64, len(cards))
			for i, card := range cards {
				got[i] = card.ID
			}
			if cards == nil || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProductCardsBatchPricesAndCovers(t *testing.T) {
	s, db := setup(t)
	insert(t, db,
		&catalog.Zone{ID: 1, Enabled: true},
		&[]catalog.Product{
			{ID: 1, ZoneID: 1, CategoryID: 3, Name: "苹果", Published: true},
			{ID: 2, ZoneID: 1, CategoryID: 4, Name: "梨", Published: true},
			{ID: 3, ZoneID: 1, CategoryID: 4, Name: "桃", Published: true},
		},
		&[]variant.SKU{
			{SKUView: variant.SKUView{ProductID: 1, SpecKey: "a", PriceCents: 1299, Available: 4}, Active: true},
			{SKUView: variant.SKUView{ProductID: 1, SpecKey: "b", PriceCents: 999, Available: 3}, Active: true},
			{SKUView: variant.SKUView{ProductID: 1, SpecKey: "c", PriceCents: 1, Available: 100}},
			{SKUView: variant.SKUView{ProductID: 2, SpecKey: "a", PriceCents: 888, Available: 6}, Active: true},
			{SKUView: variant.SKUView{ProductID: 3, SpecKey: "a", PriceCents: 300}, Active: true},
		},
		&[]media.UploadFile{
			{ID: 1, StorageKey: "apple.png", Type: "image", Status: "bound"},
			{ID: 2, StorageKey: "pear.png", Type: "image", Status: "bound"},
		},
		&[]media.ProductMedia{
			{ProductID: 1, FileID: 2, Sort: 1, Usage: "detail"},
			{ProductID: 1, FileID: 1, Sort: 2, Usage: "cover"},
			{ProductID: 2, FileID: 2, Sort: 1, Usage: "cover"},
			{ProductID: 3, FileID: 1, Sort: 1, Usage: "detail"},
		},
	)
	queries := 0
	if err := db.Callback().Query().Before("gorm:query").Register("count_queries", func(tx *gorm.DB) {
		// Building an IN subquery runs the callback without issuing SQL.
		if !tx.DryRun {
			queries++
		}
	}); err != nil {
		t.Fatal(err)
	}
	got := list[ProductCard](t, db, s.Products, "", 3)
	want := []ProductCard{
		{ID: 1, Name: "苹果", CategoryID: 3, ZoneID: 1, MinPriceCents: 999, Available: 7, CoverURL: "https://cdn.example/apple.png"},
		{ID: 2, Name: "梨", CategoryID: 4, ZoneID: 1, MinPriceCents: 888, Available: 6, CoverURL: "https://cdn.example/pear.png"},
		{ID: 3, Name: "桃", CategoryID: 4, ZoneID: 1, MinPriceCents: 300},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if queries > 5 {
		t.Fatalf("got %d queries, want at most 5 (count, page, SKUs, covers, files)", queries)
	}
}
