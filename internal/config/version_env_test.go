package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// 用已编译的测试进程重新初始化配置，检验真实环境覆盖，而不是只改包级变量。
func TestClientVersionEnvironmentOverrides(t *testing.T) {
	for _, tc := range []struct {
		name, version, userAgent, wantVersion, wantUserAgent string
		// 版本↔档案的成对关系：显式环境变量与默认值路径必须给出同一档案结论。
		wantProfile, wantExact, wantEnvPath string
	}{
		{"defaults", "", "", "4.2.3", "ZCode/4.2.3", "3.19.1", "true", "true"},
		// 显式设置成当前默认版本：验证「环境变量路径」与「默认值路径」得到同一结果，
		// 也覆盖“部署用 .env 钉死版本”这一最常见形态。
		{"explicit_current", "4.2.3", "", "4.2.3", "ZCode/4.2.3", "3.19.1", "true", "true"},
		// 上一稳定版本与上一档案都必须仍可通过环境变量显式回退。
		{"explicit_rollback_421", "4.2.1", "", "4.2.1", "ZCode/4.2.1", "3.19.1", "true", "true"},
		{"explicit_rollback_420", "4.2.0", "", "4.2.0", "ZCode/4.2.0", "3.19.1", "true", "true"},
		{"explicit_rollback_412", "4.1.2", "", "4.1.2", "ZCode/4.1.2", "3.19.1", "true", "true"},
		// 3.14.5 没有为它核验过文案，必须回落 legacy 且 exact=false（这正是告警依赖的信号）。
		{"version_override", " 3.14.5 ", "", "3.14.5", "ZCode/3.14.5", "3.16.x", "false", "false"},
		{"user_agent_override", "", "synthetic-custom-ua", "4.2.3", "synthetic-custom-ua", "3.19.1", "true", "true"},
		{"both_overrides", "3.14.5", "synthetic-custom-ua", "3.14.5", "synthetic-custom-ua", "3.16.x", "false", "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClientVersionEnvironmentHelper$", "-test.count=1")
			for _, value := range os.Environ() {
				name, _, _ := strings.Cut(value, "=")
				switch strings.ToUpper(name) {
				case "ZCODE_CLIENT_VERSION", "UPSTREAM_USER_AGENT", "ZCODE_CLIENT_AISDK_VERSION",
					"ZCODE_CLIENT_NODE_MAJOR", "ZCODE_DATA_DIR", "ZCODE_TEST_CLIENT_VERSION_HELPER":
					continue
				}
				cmd.Env = append(cmd.Env, value)
			}
			cmd.Env = append(cmd.Env,
				"ZCODE_TEST_CLIENT_VERSION_HELPER=1",
				"ZCODE_DATA_DIR="+t.TempDir(),
				"ZCODE_CLIENT_VERSION="+tc.version,
				"UPSTREAM_USER_AGENT="+tc.userAgent)
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("读取独立配置快照失败：%v\n%s", err, output)
			}
			var snapshot map[string]string
			for _, line := range strings.Split(string(output), "\n") {
				if encoded, ok := strings.CutPrefix(line, "CLIENT_VERSION_SNAPSHOT="); ok {
					if err := json.Unmarshal([]byte(encoded), &snapshot); err != nil {
						t.Fatal(err)
					}
				}
			}
			want := map[string]string{
				"version":           tc.wantVersion,
				"source_version":    tc.wantVersion,
				"user_agent":        tc.wantUserAgent,
				"source_user_agent": tc.wantUserAgent,
				"model_user_agent":  "ZCode/" + tc.wantVersion + " ai-sdk/provider-utils/4.0.27 runtime/node.js/24",
				// 关键：档案必须「精确命中」，而不是静默回落 legacy。
				"system_profile":       tc.wantProfile,
				"system_profile_exact": tc.wantExact,
				"env_reminder_path":    tc.wantEnvPath,
			}
			for name, value := range want {
				if snapshot[name] != value {
					t.Errorf("%s 应为 %q，实际 %q", name, value, snapshot[name])
				}
			}
		})
	}
}

// 只输出无凭据的版本信息；子进程数据路径始终由父用例显式隔离。
func TestClientVersionEnvironmentHelper(t *testing.T) {
	if os.Getenv("ZCODE_TEST_CLIENT_VERSION_HELPER") != "1" {
		return
	}
	headers := ZcodeSourceHeaders()
	profile, exact := ZcodeSystemProfileForExact(ZcodeClientVersion)
	output, err := json.Marshal(map[string]string{
		"version":           ZcodeClientVersion,
		"source_version":    headers["X-ZCode-App-Version"],
		"user_agent":        UserAgent,
		"source_user_agent": headers["User-Agent"],
		"model_user_agent":  ZcodeClientProfile().ModelUserAgent(),
		// 版本↔档案的成对关系也必须走真实环境变量初始化验证：只改包级变量能绕过
		// config 初始化，而默认值有可能被构建期常量替掉，两者都不能替代这条断言。
		"system_profile":       string(profile),
		"system_profile_exact": fmt.Sprintf("%t", exact),
		"env_reminder_path":    fmt.Sprintf("%t", profile.UsesUserReminderEnvironment()),
	})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("CLIENT_VERSION_SNAPSHOT=%s\n", output)
}
