package conf

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"gopkg.in/yaml.v2"
)

// The Locations.yaml files shipped in the repository parse into the
// LocationConfig structs, without unknown keys.
func TestShippedLocationsYAML(t *testing.T) {
	for file, ids := range map[string][]string{
		"config.d/Locations.yaml":            {"S3", "S3SSD", "Backend_shock", "MyAzure", "MyGCS", "tsm"},
		"devel/config.d/Locations.yaml":      {"s3"},
		"devel/Locations.yaml":               {"S3"},
		"test/config.d/Locations.yaml":       {"S3"},
		"test/config.d-minio/Locations.yaml": {"s3"},
	} {
		path := filepath.Join("..", "..", file)
		source, err := os.ReadFile(path)
		if !assert.NoError(t, err, file) {
			continue
		}
		var c Config
		if !assert.NoError(t, yaml.UnmarshalStrict(source, &c), file) {
			continue
		}

		LocationsMap = nil
		if !assert.NoError(t, readYAMLConfig(path), file) {
			continue
		}
		var got []string
		for _, loc := range c.Locations {
			got = append(got, loc.ID)
			assert.Contains(t, LocationsMap, loc.ID, file)
		}
		assert.Equal(t, ids, got, file)
		assert.Len(t, LocationsMap, len(ids), file)
	}

	// spot-check field values of the main example file
	assert.NoError(t, readYAMLConfig(filepath.Join("..", "..", "config.d", "Locations.yaml")))
	ssd := LocationsMap["S3SSD"]
	if assert.NotNil(t, ssd) {
		assert.Equal(t, "S3", ssd.Type)
		assert.Equal(t, "us-east-1", ssd.Region)
		assert.Equal(t, "ssd", ssd.Bucket)
		assert.Equal(t, 0, ssd.Priority)
		assert.Equal(t, 3, ssd.Tier)
		assert.True(t, ssd.Persistent)
	}
	if tsm := LocationsMap["tsm"]; assert.NotNil(t, tsm) {
		assert.Equal(t, "tsm_archive", tsm.Type)
		assert.Equal(t, 10, tsm.Tier)
	}
	if az := LocationsMap["MyAzure"]; assert.NotNil(t, az) {
		assert.Equal(t, "azure", az.Type)
	}
}
