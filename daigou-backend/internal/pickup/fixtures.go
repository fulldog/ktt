package pickup

import (
	"errors"

	"gorm.io/gorm"
)

// SeedLocalPoints is called within the local test-account transaction only.
// Never change a point that a tester has already edited or disabled.
func SeedLocalPoints(tx *gorm.DB) ([]Point, error) {
	if tx.Dialector.Name() != "sqlite" {
		return nil, errors.New("test pickup points require SQLite")
	}
	points := []Point{
		{Name: "联调东站", Address: "测试路 1 号", Phone: "010-00000001", BusinessHours: "09:00–18:00", Enabled: true},
		{Name: "联调西站", Address: "测试路 2 号", Phone: "010-00000002", BusinessHours: "10:00–19:00", Enabled: true},
	}
	for i, seed := range points {
		if err := tx.Where("name = ?", seed.Name).Attrs(seed).FirstOrCreate(&points[i]).Error; err != nil {
			return nil, err
		}
	}
	return points, nil
}
