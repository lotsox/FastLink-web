package clientimport

import "encoding/json"

// clientProfiles 是 flutter.config 里与「当前订阅」相关的最小字段集。
// 7.5.1 起客户端可以存多个 profile（例如换过机场/重新导入），当前使用的那个
// 由 currentProfileId 指出；旧版本只有一个 profile 且该字段为空。
type clientProfiles struct {
	CurrentProfileID string `json:"currentProfileId"`
	Profiles         []struct {
		ID               string `json:"id"`
		URL              string `json:"url"`
		SubscriptionInfo struct {
			Upload   int64 `json:"upload"`
			Download int64 `json:"download"`
			Total    int64 `json:"total"`
			Expire   int64 `json:"expire"`
		} `json:"subscriptionInfo"`
	} `json:"profiles"`
}

// parseClientProfiles 解析 flutter.config；解析失败或没有 profile 时返回 ok=false。
func parseClientProfiles(raw string) (clientProfiles, bool) {
	var root clientProfiles
	if raw == "" {
		return root, false
	}
	if err := json.Unmarshal([]byte(raw), &root); err != nil || len(root.Profiles) == 0 {
		return root, false
	}
	return root, true
}

// pickProfileIndex 选出「当前正在用」的订阅：
//  1. currentProfileId 命中的那个（7.5.1 多 profile 场景）；
//  2. 否则第一个 url 非空的（旧版本单 profile）；
//  3. 都没有就退回 0，让调用方照旧处理。
func pickProfileIndex(currentID string, ids, urls []string) int {
	if currentID != "" {
		for i, id := range ids {
			if id == currentID {
				return i
			}
		}
	}
	for i, u := range urls {
		if u != "" {
			return i
		}
	}
	return 0
}
