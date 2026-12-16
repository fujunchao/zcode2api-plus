package main

import (
	"bytes"
	"strings"
	"testing"

	"zcode2api/internal/config"
	"zcode2api/internal/web"
)

func TestClientConfigSummaryIsSeparateAndRedacted(t *testing.T) {
	oldVersion := config.ZcodeClientVersion
	config.ZcodeClientVersion = "4.2.1"
	t.Cleanup(func() { config.ZcodeClientVersion = oldVersion })
	t.Setenv("UPSTREAM_USER_AGENT", "synthetic-secret-user-agent")

	var output bytes.Buffer
	web.SetOut(&output)
	t.Cleanup(func() { web.SetOut(nil) })
	printClientConfigSummary()
	got := output.String()
	for _, want := range []string{
		"version=4.2.1", "version_status=valid", "system_profile=3.19.1",
		"system_profile_exact=true", "upstream_user_agent_override=true",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("配置摘要缺少 %q: %s", want, got)
		}
	}
	if strings.Contains(got, "synthetic-secret-user-agent") || strings.Contains(got, "初始后台密码") || strings.Contains(got, "网关 API Key") {
		t.Fatalf("配置摘要不得输出 UA 原文或密钥横幅: %s", got)
	}
}

func TestClientConfigSummaryRejectsLogInjection(t *testing.T) {
	oldVersion := config.ZcodeClientVersion
	config.ZcodeClientVersion = "4.2.1\n网关 API Key: synthetic-secret"
	t.Cleanup(func() { config.ZcodeClientVersion = oldVersion })
	t.Setenv("UPSTREAM_USER_AGENT", "")

	var output bytes.Buffer
	web.SetOut(&output)
	t.Cleanup(func() { web.SetOut(nil) })
	printClientConfigSummary()
	got := output.String()
	if !strings.Contains(got, "version=invalid version_status=invalid") || strings.Contains(got, "synthetic-secret") || strings.Count(got, "\n") != 1 {
		t.Fatalf("非法版本只应记状态，不得注入额外日志行: %q", got)
	}
}
