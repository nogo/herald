package config_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
)

// writeTempConfig writes yaml to a temp file and returns its path.
func writeTempConfig(t *testing.T, yaml string) string {
	t.Helper()
	tmp, err := os.CreateTemp(t.TempDir(), "config*.yml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = tmp.WriteString(yaml)
	tmp.Close()
	return tmp.Name()
}

func TestLoad_Valid(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_test123")

	cfg, err := config.Load("testdata/valid.yml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Server.Name != "srv2" {
		t.Errorf("server.name = %q, want %q", cfg.Server.Name, "srv2")
	}
	if cfg.Server.DeployDomain != "deploy.example.com" {
		t.Errorf("server.deploy_domain = %q", cfg.Server.DeployDomain)
	}
	if cfg.Server.GithubToken != "ghp_test123" {
		t.Errorf("github_token not expanded: got %q", cfg.Server.GithubToken)
	}

	if len(cfg.Stacks) != 4 {
		t.Fatalf("want 4 stacks, got %d", len(cfg.Stacks))
	}

	budget := cfg.Stacks["budget"]
	if budget.Repo != "nogo/budget-app" {
		t.Errorf("budget.repo = %q", budget.Repo)
	}
	if budget.Compose != "compose.yml" {
		t.Errorf("budget.compose = %q, want compose.yml", budget.Compose)
	}
	if len(budget.Secrets) != 1 || budget.Secrets[0].Type != "env" {
		t.Errorf("budget secrets: %+v", budget.Secrets)
	}
	if budget.Preview == nil {
		t.Error("budget.preview is nil")
	}

	nextcloud := cfg.Stacks["nextcloud"]
	if nextcloud.Path != "stacks/nextcloud" {
		t.Errorf("nextcloud.path = %q", nextcloud.Path)
	}
	if nextcloud.UpdateScript != "stacks/nextcloud/update.sh" {
		t.Errorf("nextcloud.update = %q", nextcloud.UpdateScript)
	}

}

func TestLoad_DefaultBranchAndCompose(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt/deploy
stacks:
  myapp:
    repo: owner/repo
    domain: myapp.example.com
`)
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	stack := cfg.Stacks["myapp"]
	if stack.Branch != "main" {
		t.Errorf("default branch = %q, want main", stack.Branch)
	}
	if stack.Compose != "compose.yml" {
		t.Errorf("default compose = %q, want compose.yml", stack.Compose)
	}

}

func TestLoad_PathStack(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt/deploy
stacks:
  myservice:
    path: stacks/myservice
    domain: myservice.example.com
    auto_deploy: true
    update: stacks/myservice/update.sh
`)
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	stack := cfg.Stacks["myservice"]
	if stack.Path != "stacks/myservice" {
		t.Errorf("path = %q", stack.Path)
	}
	if !stack.AutoDeploy {
		t.Error("auto_deploy should be true")
	}
	if stack.UpdateScript != "stacks/myservice/update.sh" {
		t.Errorf("update = %q", stack.UpdateScript)
	}
	// Path stacks get no branch/compose defaults.
	if stack.Branch != "" {
		t.Errorf("path stack should have no branch, got %q", stack.Branch)
	}
	if stack.Compose != "" {
		t.Errorf("path stack should have no compose, got %q", stack.Compose)
	}

}

func TestLoad_DefaultPort(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
`)
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server.Port != 9483 {
		t.Errorf("default port = %d, want 9483", cfg.Server.Port)
	}
	if cfg.Server.AcmeEmail != "ops@example.com" {
		t.Errorf("acme_email = %q, want the configured value (it is never derived)", cfg.Server.AcmeEmail)
	}
}

func TestLoad_AcmeEmailRequired(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  services_dir: /opt
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected an error when acme_email is missing")
	}
	if !strings.Contains(err.Error(), "server.acme_email is required") {
		t.Errorf("error = %v, want it to name server.acme_email", err)
	}
}

func TestLoad_MissingServerName(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	assertContains(t, err.Error(), "server.name")
}

func TestLoad_MissingDomain(t *testing.T) {
	_, err := config.Load("testdata/invalid_missing_domain.yml")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	assertContains(t, err.Error(), "domain is required")
	assertContains(t, err.Error(), "budget")
}

func TestLoad_DuplicateDomain(t *testing.T) {
	_, err := config.Load("testdata/invalid_duplicate_domain.yml")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	assertContains(t, err.Error(), "shared.example.com")
}

func TestLoad_PathTraversalRejected(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  myapp:
    path: ../../etc/secrets
    domain: myapp.example.com
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for path with .. traversal")
	}
	assertContains(t, err.Error(), "relative path within the IaC repo")
}

func TestLoad_InvalidStackName(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  "../evil":
    path: stacks/x
    domain: myapp.example.com
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for invalid stack name")
	}
	assertContains(t, err.Error(), "name must match")
}

func TestLoad_MissingSource(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  myapp:
    domain: myapp.example.com
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for stack with no repo or path")
	}
	assertContains(t, err.Error(), "one of repo or path is required")
}

func TestLoad_BothRepoAndPath(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  myapp:
    repo: owner/repo
    path: stacks/myapp
    domain: myapp.example.com
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for stack with both repo and path")
	}
	assertContains(t, err.Error(), "mutually exclusive")
}

func TestLoad_InvalidSecretType(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  myapp:
    repo: owner/repo
    branch: main
    domain: myapp.example.com
    secrets:
      - key: myapp/secret
        type: invalid-type
        target: MY_SECRET
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	assertContains(t, err.Error(), "invalid-type")
}

func TestLoad_PreviewEnabledWithoutDomain(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  myapp:
    repo: owner/repo
    branch: main
    domain: myapp.example.com
    preview:
      enabled: true
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	assertContains(t, err.Error(), "preview.domain")
}

func TestLoad_PreviewDomainWithoutWildcard(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  myapp:
    repo: owner/repo
    branch: main
    domain: myapp.example.com
    preview:
      enabled: true
      domain: preview.example.com
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	assertContains(t, err.Error(), "wildcard")
}

func TestLoad_PathStackWithBranch(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  svc:
    path: stacks/svc
    domain: svc.example.com
    branch: main
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for path stack with branch")
	}
	assertContains(t, err.Error(), "branch")
}

func TestLoad_PathStackWithTag(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  svc:
    path: stacks/svc
    domain: svc.example.com
    tag: v1.0.0
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for path stack with tag")
	}
	assertContains(t, err.Error(), "tag")
}

func TestLoad_PathStackWithPreview(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  svc:
    path: stacks/svc
    domain: svc.example.com
    preview:
      enabled: false
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for path stack with preview")
	}
	assertContains(t, err.Error(), "preview")
}

func TestLoad_PathStackWithCompose(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  svc:
    path: stacks/svc
    domain: svc.example.com
    compose: compose.yml
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for path stack with compose")
	}
	assertContains(t, err.Error(), "compose")
}

func TestLoad_TagAndBranchExclusive(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  myapp:
    repo: owner/repo
    branch: main
    tag: v1.0.0
    domain: myapp.example.com
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for tag+branch set")
	}
	assertContains(t, err.Error(), "mutually exclusive")
}

func TestLoad_TagPatternRequiresBranch(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  myapp:
    repo: owner/repo
    tag: v1.0.0
    tag_pattern: "v*"
    domain: myapp.example.com
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for tag_pattern with tag")
	}
	assertContains(t, err.Error(), "tag_pattern")
}

func TestLoad_GenerateValidation(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  myapp:
    repo: owner/repo
    branch: main
    domain: myapp.example.com
    secrets:
      - key: myapp/secret
        type: env
        target: MY_SECRET
        generate: invalid-algo
`)
	_, err := config.Load(tmp)
	if err == nil {
		t.Fatal("expected error for invalid generate value")
	}
	assertContains(t, err.Error(), "generate")
}

func TestLoad_GithubTokenEnvVar(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_test123")

	cfg, err := config.Load("testdata/valid.yml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server.GithubToken != "ghp_test123" {
		t.Errorf("github_token not expanded: got %q", cfg.Server.GithubToken)
	}
}

func TestLoad_GithubTokenUnsetWarning(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")

	cfg, err := config.Load("testdata/valid.yml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server.GithubToken != "" {
		t.Errorf("expected empty token, got %q", cfg.Server.GithubToken)
	}
}

func TestLoad_FileNotFound(t *testing.T) {
	_, err := config.Load("testdata/nonexistent.yml")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

// --- Round-trip parsing ---

func TestLoad_RepoStackWithTagPattern(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt/deploy
stacks:
  myapp:
    repo: owner/repo
    branch: main
    tag_pattern: "v*"
    domain: myapp.example.com
    config: config/myapp.yml
    override: |
      services:
        app:
          environment:
            EXTRA: value
    env_file: .env.prod
`)
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	s := cfg.Stacks["myapp"]
	if s.Branch != "main" {
		t.Errorf("branch = %q, want main", s.Branch)
	}
	if s.TagPattern != "v*" {
		t.Errorf("tag_pattern = %q, want v*", s.TagPattern)
	}
	if s.ConfigFile != "config/myapp.yml" {
		t.Errorf("config = %q, want config/myapp.yml", s.ConfigFile)
	}
	if s.EnvFile != ".env.prod" {
		t.Errorf("env_file = %q, want .env.prod", s.EnvFile)
	}
	if !strings.Contains(s.Override, "EXTRA") {
		t.Errorf("override missing expected content: %q", s.Override)
	}
}

func TestLoad_RepoStackWithTag(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt/deploy
stacks:
  myapp:
    repo: owner/repo
    tag: v1.2.3
    domain: myapp.example.com
`)
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	s := cfg.Stacks["myapp"]
	if s.Tag != "v1.2.3" {
		t.Errorf("tag = %q, want v1.2.3", s.Tag)
	}
	// Tag stacks must not get a branch default.
	if s.Branch != "" {
		t.Errorf("tag stack should have no branch, got %q", s.Branch)
	}
}

func TestLoad_PathStackFullRoundTrip(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt/deploy
stacks:
  myservice:
    path: stacks/myservice
    domain: myservice.example.com
    auto_deploy: true
    update: stacks/myservice/update.sh
    env_file: .env.svc
    config: config/myservice.yml
    secrets:
      - key: myservice/token
        type: env
        target: API_TOKEN
      - key: myservice/cert
        type: docker-secret
        target: tls_cert
`)
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	s := cfg.Stacks["myservice"]
	if s.Path != "stacks/myservice" {
		t.Errorf("path = %q", s.Path)
	}
	if s.EnvFile != ".env.svc" {
		t.Errorf("env_file = %q", s.EnvFile)
	}
	if s.ConfigFile != "config/myservice.yml" {
		t.Errorf("config = %q", s.ConfigFile)
	}
	if len(s.Secrets) != 2 {
		t.Fatalf("want 2 secrets, got %d", len(s.Secrets))
	}
	if s.Secrets[0].Type != "env" || s.Secrets[0].Target != "API_TOKEN" {
		t.Errorf("secrets[0] = %+v", s.Secrets[0])
	}
	if s.Secrets[1].Type != "docker-secret" || s.Secrets[1].Target != "tls_cert" {
		t.Errorf("secrets[1] = %+v", s.Secrets[1])
	}
}

// --- Edge cases ---

func TestLoad_EmptyStacks(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt/deploy
stacks: {}
`)
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("empty stacks should be valid: %v", err)
	}
	if len(cfg.Stacks) != 0 {
		t.Errorf("want 0 stacks, got %d", len(cfg.Stacks))
	}
}

func TestLoad_StackNameVariants(t *testing.T) {
	tmp := writeTempConfig(t, `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt/deploy
stacks:
  my-app:
    repo: owner/repo
    domain: my-app.example.com
  my_service:
    path: stacks/my_service
    domain: my-service.example.com
`)
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := cfg.Stacks["my-app"]; !ok {
		t.Error("missing stack my-app")
	}
	if _, ok := cfg.Stacks["my_service"]; !ok {
		t.Error("missing stack my_service")
	}
}

// --- Table-driven validation errors ---

func TestLoad_ValidationErrors(t *testing.T) {
	serverBlock := `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt/deploy
`
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "github_token without deploy_domain",
			yaml: `
server:
  name: test
  services_dir: /opt/deploy
  acme_email: ops@example.com
  github_token: ghp_abc
`,
			wantErr: "server.deploy_domain",
		},
		{
			name: "missing services_dir",
			yaml: `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
`,
			wantErr: "server.services_dir",
		},
		{
			name: "invalid upstream",
			yaml: serverBlock + `
stacks:
  ha:
    path: stacks/ha
    domain: ha.example.com
    upstream: 8123
`,
			wantErr: `stack "ha": upstream "8123"`,
		},
		{
			name: "upstream host must be host or an IP",
			yaml: serverBlock + `
stacks:
  ha:
    path: stacks/ha
    domain: ha.example.com
    upstream: example.com:8123
`,
			wantErr: `stack "ha": upstream "example.com:8123"`,
		},
		{
			name: "non-numeric routing port",
			yaml: serverBlock + `
stacks:
  myapp:
    repo: owner/myapp
    domain: myapp.example.com
    port: http
`,
			wantErr: `port "http"`,
		},
		{
			name: "invalid repo format - no slash",
			yaml: serverBlock + `
stacks:
  myapp:
    repo: invalid-no-slash
    branch: main
    domain: myapp.example.com
`,
			wantErr: "owner/name format",
		},
		{
			name: "invalid repo format - too many slashes",
			yaml: serverBlock + `
stacks:
  myapp:
    repo: owner/repo/extra
    branch: main
    domain: myapp.example.com
`,
			wantErr: "owner/name format",
		},
		{
			name: "invalid tag_pattern glob",
			yaml: serverBlock + `
stacks:
  myapp:
    repo: owner/repo
    branch: main
    tag_pattern: "v[invalid"
    domain: myapp.example.com
`,
			wantErr: "not a valid glob",
		},
		{
			name: "config with absolute path",
			yaml: serverBlock + `
stacks:
  myapp:
    repo: owner/repo
    branch: main
    domain: myapp.example.com
    config: /etc/myapp/config.yml
`,
			wantErr: "relative path",
		},
		{
			name: "config with dotdot traversal",
			yaml: serverBlock + `
stacks:
  myapp:
    repo: owner/repo
    branch: main
    domain: myapp.example.com
    config: ../escape/config.yml
`,
			wantErr: "relative path",
		},
		{
			name: "length without generate",
			yaml: serverBlock + `
stacks:
  myapp:
    repo: owner/repo
    branch: main
    domain: myapp.example.com
    secrets:
      - key: myapp/secret
        type: env
        target: MY_SECRET
        length: 32
`,
			wantErr: "length requires generate",
		},
		{
			name: "length below minimum",
			yaml: serverBlock + `
stacks:
  myapp:
    repo: owner/repo
    branch: main
    domain: myapp.example.com
    secrets:
      - key: myapp/secret
        type: env
        target: MY_SECRET
        generate: base64
        length: 8
`,
			wantErr: "between 16 and 512",
		},
		{
			name: "length above maximum",
			yaml: serverBlock + `
stacks:
  myapp:
    repo: owner/repo
    branch: main
    domain: myapp.example.com
    secrets:
      - key: myapp/secret
        type: env
        target: MY_SECRET
        generate: hex
        length: 1024
`,
			wantErr: "between 16 and 512",
		},
		{
			name: "path stack with tag_pattern",
			yaml: serverBlock + `
stacks:
  svc:
    path: stacks/svc
    domain: svc.example.com
    tag_pattern: "v*"
`,
			wantErr: "tag_pattern",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := writeTempConfig(t, tc.yaml)
			_, err := config.Load(tmp)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			assertContains(t, err.Error(), tc.wantErr)
		})
	}
}

func assertContains(t *testing.T, s, substr string) {
	t.Helper()
	if !strings.Contains(s, substr) {
		t.Errorf("expected %q to contain %q", s, substr)
	}
}

func TestLoadTLS(t *testing.T) {
	for _, tc := range []struct{ tls, want string }{
		{"", ""},
		{"  tls:\n    dns: hetzner\n", ""},
		{"  tls:\n    dns: hetzner\n    wildcard: '*.example.com'\n", ""},
		{"  tls:\n    dns: other\n", "server.tls.dns"},
		{"  tls:\n    wildcard: '*.example.com'\n", "server.tls.dns"},
		{"  tls:\n    dns: hetzner\n    wildcard: example.com\n", "server.tls.wildcard"},
		{"  tls:\n    dns: hetzner\n    resolvers: [1.1.1.1, '9.9.9.9:53', '2606:4700:4700::1111']\n", ""},
		{"  tls:\n    dns: hetzner\n    resolvers: [dns.example.com]\n", "server.tls.resolvers"},
		{"  tls:\n    dns: hetzner\n    resolvers: ['']\n", "server.tls.resolvers"},
		{"  tls:\n    dns: hetzner\n    propagation_delay: 30s\n", ""},
		{"  tls:\n    dns: hetzner\n    propagation_delay: '30'\n", "server.tls.propagation_delay"},
		{"  tls:\n    dns: hetzner\n    propagation_delay: -5s\n", "server.tls.propagation_delay"},
	} {
		t.Run(tc.tls, func(t *testing.T) {
			_, err := config.Load(writeTempConfig(t, "server:\n  name: test\n  deploy_domain: deploy.example.com\n  services_dir: /srv\n  acme_email: ops@example.com\n"+tc.tls))
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
}

func TestLoad_NoDeployDomainWithoutGitHubToken(t *testing.T) {
	path := writeTempConfig(t, `
server:
  name: pi
  services_dir: /opt/deploy
  acme_email: ops@example.com
`)
	if _, err := config.Load(path); err != nil {
		t.Fatalf("config without deploy_domain and github_token should validate: %v", err)
	}
}

func TestGitHubRepos(t *testing.T) {
	cfg := &config.Config{Stacks: map[string]config.Stack{
		"budget":   {Repo: "nogo/budget-app"},
		"tracker":  {Repo: "nogo/budget-app"},
		"sidenote": {Repo: "nogo/sidenote"},
		"klimpern": {Path: "klimpern"},
	}}
	cases := []struct {
		iacRepo string
		want    []string
	}{
		{"", []string{"nogo/budget-app", "nogo/sidenote"}},
		{"nogo/srv1", []string{"nogo/budget-app", "nogo/sidenote", "nogo/srv1"}},
		{"nogo/budget-app", []string{"nogo/budget-app", "nogo/sidenote"}},
	}
	for _, tc := range cases {
		if got := cfg.GitHubRepos(tc.iacRepo); !slices.Equal(got, tc.want) {
			t.Errorf("GitHubRepos(%q) = %v, want %v", tc.iacRepo, got, tc.want)
		}
	}

	pathOnly := &config.Config{Stacks: map[string]config.Stack{"klimpern": {Path: "klimpern"}}}
	if got := pathOnly.GitHubRepos(""); len(got) != 0 {
		t.Errorf("path stacks and a local server repo: GitHubRepos = %v, want none", got)
	}
}

func TestLoad_Routes(t *testing.T) {
	const head = `
server:
  name: test
  deploy_domain: deploy.example.com
  acme_email: ops@example.com
  services_dir: /opt/deploy
stacks:
  app:
    path: stacks/app
    domain: app.example.com
`
	tests := []struct {
		name    string
		routes  string
		wantErr string // empty means valid
	}{
		{"valid", "routes:\n  sidenote:\n    domain: note.example.com\n    upstream: 192.168.42.12:7300\n", ""},
		{"missing domain", "routes:\n  sidenote:\n    upstream: 192.168.42.12:7300\n", `route "sidenote": domain is required`},
		{"missing upstream", "routes:\n  sidenote:\n    domain: note.example.com\n", `route "sidenote"`},
		{"invalid upstream", "routes:\n  sidenote:\n    domain: note.example.com\n    upstream: friday:7300\n", `route "sidenote"`},
		{"bad port", "routes:\n  sidenote:\n    domain: note.example.com\n    upstream: 192.168.42.12:99999\n", `route "sidenote"`},
		{"host upstream", "routes:\n  sidenote:\n    domain: note.example.com\n    upstream: host:7300\n", `route "sidenote"`},
		{"domain of a stack", "routes:\n  sidenote:\n    domain: app.example.com\n    upstream: 192.168.42.12:7300\n", `route "sidenote": domain "app.example.com" already used by stack:app`},
		{"domain of a route", "routes:\n  a:\n    domain: x.example.com\n    upstream: 192.168.42.12:1\n  b:\n    domain: x.example.com\n    upstream: 192.168.42.12:2\n", `route "b": domain "x.example.com" already used by route:a`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := config.Load(writeTempConfig(t, head+tt.routes))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got := cfg.Routes["sidenote"].Upstream; got != "192.168.42.12:7300" {
					t.Errorf("upstream = %q", got)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestLoad_QuadletStack(t *testing.T) {
	const head = `
server:
  name: test
  acme_email: ops@example.com
  services_dir: /opt
stacks:
`
	tests := []struct {
		name    string
		stack   string
		wantErr string // "" means valid
	}{
		{"without domain", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n", ""},
		{"domain with upstream", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    domain: mail.example.com\n    upstream: host:8080\n", ""},
		{"secret without type", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    secrets:\n      - key: mail/admin\n        target: admin_password\n        generate: hex\n", ""},
		{"explicit compose", "  wiki:\n    path: stacks/wiki\n    runtime: compose\n    domain: wiki.example.com\n", ""},
		{"unknown runtime", "  mail:\n    path: stacks/mail\n    runtime: nomad\n", `stack "mail": runtime must be`},
		{"repo source", "  mail:\n    repo: me/mail\n    runtime: quadlet\n", "runtime quadlet supports path stacks only"},
		{"another stack's secret", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    secrets:\n      - key: budget/session\n        target: s\n", "must start with mail/"},
		{"daemon secret", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    secrets:\n      - key: herald/github_token\n        target: s\n", "must start with mail/"},
		{"name too long for its user", "  abcdefghijklmnopqrstuvwxyz:\n    path: stacks/mail\n    runtime: quadlet\n", "at most 25 characters"},
		{"domain without upstream", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    domain: mail.example.com\n", "needs upstream"},
		{"upstream without domain", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    upstream: host:8080\n", "upstream needs domain"},
		{"service", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    service: web\n", "service is not valid for runtime quadlet"},
		{"port", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    port: \"80\"\n", "port is not valid for runtime quadlet"},
		{"override", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    override: \"x: 1\"\n", "override is not valid for runtime quadlet"},
		{"env_file", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    env_file: x.env\n", "env_file is not valid for runtime quadlet"},
		{"config", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    config: x.env\n", "config is not valid for runtime quadlet"},
		{"update", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    update: up.sh\n", "update is not valid for runtime quadlet"},
		{"secret type", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    secrets:\n      - key: mail/admin\n        type: env\n        target: ADMIN\n", "type is not used by runtime quadlet"},
		{"secret without target", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    secrets:\n      - key: mail/admin\n", "target is required"},
		{"secret target with slash", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    secrets:\n      - key: mail/admin\n        target: a/b\n", "must not contain"},
		{"compose still needs domain", "  wiki:\n    path: stacks/wiki\n", "domain is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := config.Load(writeTempConfig(t, head+tt.stack))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Load succeeded, want error containing %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestLoad_QuadletDomainStaysUnique(t *testing.T) {
	_, err := config.Load(writeTempConfig(t, `
server:
  name: test
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  mail:
    path: stacks/mail
    runtime: quadlet
    domain: mail.example.com
    upstream: host:8080
  wiki:
    path: stacks/wiki
    domain: mail.example.com
`))
	if err == nil {
		t.Fatal("Load succeeded, want duplicate domain error")
	}
	assertContains(t, err.Error(), "already used by stack:mail")
}

// NeedsProxy is true for anything Caddy serves, and false for a server whose
// stacks have no domain, such as a mail server that terminates its own TLS.
func TestNeedsProxy(t *testing.T) {
	quadlet := config.Stack{Path: "stacks/mail", Runtime: config.RuntimeQuadlet}
	tests := []struct {
		name string
		cfg  config.Config
		want bool
	}{
		{"nothing", config.Config{Stacks: map[string]config.Stack{"mail": quadlet}}, false},
		{"deploy domain", config.Config{Server: config.Server{DeployDomain: "herald.example.com"}}, true},
		{"route", config.Config{Routes: map[string]config.Route{"r": {Domain: "a.example.com", Upstream: "10.0.0.1:80"}}}, true},
		{"wildcard", config.Config{Server: config.Server{TLS: &config.TLSConfig{DNS: "hetzner", Wildcard: "*.example.com"}}}, true},
		{"stack domain", config.Config{Stacks: map[string]config.Stack{"wiki": {Path: "stacks/wiki", Domain: "wiki.example.com"}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.NeedsProxy(); got != tt.want {
				t.Errorf("NeedsProxy() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasComposeStacks(t *testing.T) {
	cfg := config.Config{Stacks: map[string]config.Stack{"mail": {Path: "stacks/mail", Runtime: config.RuntimeQuadlet}}}
	if cfg.HasComposeStacks() {
		t.Error("HasComposeStacks() = true with only a quadlet stack")
	}
	cfg.Stacks["app"] = config.Stack{Path: "stacks/app", Domain: "app.example.com"}
	if !cfg.HasComposeStacks() {
		t.Error("HasComposeStacks() = false with a compose stack")
	}
}

// server.proxy is an explicit server choice. A compose stack cannot be served
// by the Quadlet Caddy, which reads no Docker labels.
func TestLoad_ServerProxy(t *testing.T) {
	const head = "server:\n  name: test\n  acme_email: ops@example.com\n  services_dir: /opt\n"
	tests := []struct {
		name, yaml, wantErr string
	}{
		{"default", head, ""},
		{"quadlet with quadlet stacks", head + "  proxy: quadlet\nstacks:\n  mail:\n    path: stacks/mail\n    runtime: quadlet\n", ""},
		{"unknown value", head + "  proxy: nginx\n", `server.proxy must be "docker" or "quadlet"`},
		{"quadlet with compose stack", head + "  proxy: quadlet\nstacks:\n  wiki:\n    path: stacks/wiki\n    domain: wiki.example.com\n", `stack "wiki": a compose stack is routed through caddy-docker-proxy`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := config.Load(writeTempConfig(t, tt.yaml))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Load error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestNeedsDocker(t *testing.T) {
	quadlet := config.Stack{Path: "stacks/mail", Runtime: config.RuntimeQuadlet}
	tests := []struct {
		name string
		cfg  config.Config
		want bool
	}{
		{"nothing", config.Config{}, false},
		{"quadlet stack without domain", config.Config{Stacks: map[string]config.Stack{"mail": quadlet}}, false},
		{"compose stack", config.Config{Stacks: map[string]config.Stack{"wiki": {Path: "stacks/wiki", Domain: "w.example.com"}}}, true},
		{"domain with default proxy", config.Config{Server: config.Server{DeployDomain: "h.example.com"}}, true},
		{"domain with quadlet proxy", config.Config{Server: config.Server{DeployDomain: "h.example.com", Proxy: config.ProxyQuadlet}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.NeedsDocker(); got != tt.want {
				t.Errorf("NeedsDocker = %v, want %v", got, tt.want)
			}
		})
	}
}

// Stack names that would collide with Caddy's compose project or Quadlet
// units, or with preview projects, are refused before anything deploys.
func TestLoad_ReservedStackNames(t *testing.T) {
	const head = "server:\n  name: test\n  acme_email: ops@example.com\n  services_dir: /opt\nstacks:\n"
	for _, name := range []string{"caddy", "herald", "herald-caddy", "preview-x"} {
		t.Run(name, func(t *testing.T) {
			yaml := head + "  " + name + ":\n    path: stacks/x\n    runtime: quadlet\n"
			_, err := config.Load(writeTempConfig(t, yaml))
			if err == nil || !strings.Contains(err.Error(), "name is reserved") {
				t.Fatalf("Load error = %v, want a reserved-name refusal", err)
			}
		})
	}
	if _, err := config.Load(writeTempConfig(t, head+"  heraldry:\n    path: stacks/x\n    runtime: quadlet\n")); err != nil {
		t.Errorf("a name merely starting with herald was refused: %v", err)
	}
}
