package conf

import "testing"

func TestValidateCache(t *testing.T) {
	saved := []interface{}{PATH_CACHE, CACHE_TTL, CACHE_HIGH_WATERMARK, CACHE_LOW_WATERMARK}
	defer func() {
		PATH_CACHE = saved[0].(string)
		CACHE_TTL, CACHE_HIGH_WATERMARK, CACHE_LOW_WATERMARK = saved[1].(int), saved[2].(int), saved[3].(int)
	}()
	for _, c := range []struct {
		path           string
		ttl, high, low int
		ok             bool
	}{
		{"/cache", 24, 95, 90, true}, // the defaults
		{"/cache", 1, 100, 1, true},
		{"/cache", 1, 60, 40, true},
		{"/cache", 0, 95, 90, false},
		{"/cache", -1, 95, 90, false},
		{"/cache", 24, 90, 90, false},
		{"/cache", 24, 80, 90, false},
		{"/cache", 24, 101, 90, false},
		{"/cache", 24, 95, 0, false},
		{"", 0, 0, 0, true}, // no cache: not checked
	} {
		PATH_CACHE, CACHE_TTL, CACHE_HIGH_WATERMARK, CACHE_LOW_WATERMARK = c.path, c.ttl, c.high, c.low
		if err := validateCache(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
}
