package main

import (
	"strings"
	"testing"
)

func TestParseXrayVersion(t *testing.T) {
	out := "Xray 26.11.9 (Xray, Penetrates Everything.) 676eaf6 (go1.27.3 windows/amd64)\nA unified platform for anti-censorship.\n"
	if got := parseXrayVersion(out); got != "26.11.9" {
		t.Errorf("parseXrayVersion = %q, want 26.11.9", got)
	}
	if got := parseXrayVersion("unexpected output"); got != "" {
		t.Errorf("parseXrayVersion(unexpected) = %q, want empty", got)
	}
}

func TestParseXrayBalancerInfos(t *testing.T) {
	out := `{
    "balancer": {
        "override": {},
        "principleTarget": {"tag": ["proxy-a", "proxy-b"]}
    }
}
{
    "balancer": {
        "override": {"target": "proxy-b"},
        "principleTarget": {"tag": ["other"]}
    }
}`
	infos, err := parseXrayBalancerInfos(out, []string{"proxy", "other"})
	if err != nil {
		t.Fatalf("parseXrayBalancerInfos: %v", err)
	}
	if info := infos["proxy"]; info.Override != "" || strings.Join(info.Targets, ",") != "proxy-a,proxy-b" {
		t.Errorf("proxy info = %+v", info)
	}
	if info := infos["other"]; info.Override != "proxy-b" || strings.Join(info.Targets, ",") != "other" {
		t.Errorf("other info = %+v", info)
	}

	if _, err := parseXrayBalancerInfos(`not json`, []string{"proxy"}); err == nil {
		t.Error("expected an error for invalid output")
	}
	if _, err := parseXrayBalancerInfos(`{"balancer":{}}`, []string{"proxy", "other"}); err == nil {
		t.Error("expected an error when fewer responses than requested tags")
	}
}
