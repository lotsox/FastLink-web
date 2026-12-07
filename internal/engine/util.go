package engine

import (
	"encoding/json"
	"net/url"
)

func jsonUnmarshal(b []byte, v interface{}) error { return json.Unmarshal(b, v) }

func urlPathEscape(s string) string  { return url.PathEscape(s) }
func urlQueryEscape(s string) string { return url.QueryEscape(s) }

// speedTestURL 是统一测速目标（204，体积小）
const SpeedTestURL = "https://cp.cloudflare.com/generate_204"
