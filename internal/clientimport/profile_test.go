package clientimport

import "testing"

func TestPickProfileIndexPrefersCurrentProfile(t *testing.T) {
	// 7.5.1：两个 profile，当前用的是第二个；第一个 url 为空
	idx := pickProfileIndex("p2", []string{"p1", "p2"}, []string{"", "apex-url-v2:bbb"})
	if idx != 1 {
		t.Fatalf("currentProfileId 命中时应选 1，得 %d", idx)
	}
}

func TestPickProfileIndexFallsBackToFirstNonEmpty(t *testing.T) {
	idx := pickProfileIndex("", []string{"p1", "p2"}, []string{"", "apex-url-v2:bbb"})
	if idx != 1 {
		t.Fatalf("无 currentProfileId 时应选第一个 url 非空的（1），得 %d", idx)
	}
}

func TestPickProfileIndexLegacySingleProfile(t *testing.T) {
	idx := pickProfileIndex("", []string{"p1"}, []string{"apex-url-v2:aaa"})
	if idx != 0 {
		t.Fatalf("旧版单 profile 应选 0，得 %d", idx)
	}
}

func TestPickProfileIndexUnknownCurrentID(t *testing.T) {
	// currentProfileId 指向不存在的 profile：退回第一个 url 非空的
	idx := pickProfileIndex("ghost", []string{"p1", "p2"}, []string{"", "apex-url-v2:bbb"})
	if idx != 1 {
		t.Fatalf("未知 currentProfileId 应回退到 1，得 %d", idx)
	}
}

func TestParseClientProfiles(t *testing.T) {
	raw := `{"currentProfileId":"p2","profiles":[
		{"id":"p1","url":"","subscriptionInfo":{"upload":1,"download":2,"total":10,"expire":1700000000}},
		{"id":"p2","url":"apex-url-v2:bbb","subscriptionInfo":{"upload":5,"download":6,"total":20,"expire":1800000000}}]}`
	root, ok := parseClientProfiles(raw)
	if !ok {
		t.Fatal("应解析成功")
	}
	if root.CurrentProfileID != "p2" || len(root.Profiles) != 2 {
		t.Fatalf("解析结果不对: %+v", root)
	}
	i := pickProfileIndex(root.CurrentProfileID,
		[]string{root.Profiles[0].ID, root.Profiles[1].ID},
		[]string{root.Profiles[0].URL, root.Profiles[1].URL})
	if i != 1 {
		t.Fatalf("应选中当前 profile 1，得 %d", i)
	}
	if root.Profiles[i].SubscriptionInfo.Upload != 5 {
		t.Fatalf("应取到当前 profile 的流量，得 %d", root.Profiles[i].SubscriptionInfo.Upload)
	}
}

func TestParseClientProfilesEmpty(t *testing.T) {
	if _, ok := parseClientProfiles(""); ok {
		t.Fatal("空字符串应返回 false")
	}
	if _, ok := parseClientProfiles(`{"profiles":[]}`); ok {
		t.Fatal("无 profile 应返回 false")
	}
	if _, ok := parseClientProfiles(`not-json`); ok {
		t.Fatal("非法 JSON 应返回 false")
	}
}
