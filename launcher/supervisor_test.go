package launcher

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/endpoint"
	"github.com/pompon0/pompon0-qwen/internal/entrypoint"
	"github.com/pompon0/pompon0-qwen/internal/process"
	"github.com/pompon0/pompon0-qwen/launcher/containerinit"
	initconfig "github.com/pompon0/pompon0-qwen/launcher/containerinit/config"
	"github.com/pompon0/pompon0-qwen/launcher/request"
	"github.com/pompon0/pompon0-qwen/sandbox"
	"github.com/pompon0/pompon0-qwen/sandbox/rootfs"
	"github.com/pompon0/pompon0-qwen/settings"
	"github.com/pompon0/pompon0-qwen/terminal"
	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/scope"
	"golang.org/x/sys/unix"
)

// inSandboxSupervisor re-executes a test using the launcher's setup namespaces.
func inSandboxSupervisor(t *testing.T) (ns.User, bool) {
	t.Helper()
	const child = "QWEN_TEST_SANDBOX_SUPERVISOR"
	const callerUID = "QWEN_TEST_CALLER_UID"
	const callerGID = "QWEN_TEST_CALLER_GID"
	if os.Getenv(child) == t.Name() {
		uid, err := strconv.ParseUint(os.Getenv(callerUID), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		gid, err := strconv.ParseUint(os.Getenv(callerGID), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		return ns.User{UID: uint32(uid), GID: uint32(gid)}, true
	}
	if os.Geteuid() == 0 {
		t.Skip("requires a non-root caller")
	}
	user := ns.GetUser()
	attrs, err := ns.RootAttrs(user, syscall.CLONE_NEWUSER|syscall.CLONE_NEWNS)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	cmd.SysProcAttr = attrs
	cmd.Env = append(os.Environ(), child+"="+t.Name(), fmt.Sprintf("%s=%d", callerUID, user.UID), fmt.Sprintf("%s=%d", callerGID, user.GID))
	output, err := cmd.CombinedOutput()
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("cannot create the setup namespaces: %v", err)
	}
	if err != nil {
		t.Fatalf("run test in setup namespaces: %v\n%s", err, output)
	}
	t.Logf("%s", output)
	return ns.User{}, false
}

// testCrun builds a real OCI bundle configuration inside the setup namespaces.
func testCrun(t *testing.T) (*crun.CrunConfig, bool) {
	t.Helper()
	user, ready := inSandboxSupervisor(t)
	if !ready {
		return nil, false
	}
	executable, err := exec.LookPath("crun")
	if err != nil {
		t.Skip("crun is required")
	}
	runtime, err := utils.ResolveAbsPath(executable)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tools.SeccompProfile.String()); os.IsNotExist(err) {
		t.Skip("missing the containers-common seccomp profile")
	}
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	directory := testTempDir(t)
	workspace := directory.Join("workspace")
	if _, err := workspace.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	params := rootfs.Params{Home: "/workspace", User: user, Username: testUsername(t, user)}
	mounts, err := params.Generate()
	if err != nil {
		t.Fatal(err)
	}
	// These runtime tests exercise crun without starting pasta.
	delete(mounts, "/dev/net/tun")
	namespace, err := ns.NewNetNS()
	if err != nil {
		t.Fatal(err)
	}
	netns, err := os.Readlink(namespace.Path().String())
	if err != nil {
		t.Fatal(err)
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	_, filters, found := strings.Cut(string(status), "Seccomp_filters:\t")
	if !found {
		t.Fatal("missing seccomp filter count")
	}
	setupFilters, _, _ := strings.Cut(filters, "\n")
	launcher, err := utils.ResolveAbsPath(testExe)
	if err != nil {
		t.Fatal(err)
	}
	mounts[sandboxLauncherPath] = crun.Mount{Host: utils.Some(launcher)}
	mounts["/workspace"] = crun.Mount{Host: utils.Some(workspace), Writable: true}
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = null.Close() })
	return &crun.CrunConfig{
		Crun:             runtime,
		User:             user,
		NetNS:            namespace,
		Mounts:           mounts,
		WorkingDirectory: "/workspace",
		Files:            []*os.File{null, null, null},
		Environment: map[string]string{
			"HOME": "/workspace", "PATH": "/usr/bin", "EXPECTED_UID": fmt.Sprint(user.UID), "EXPECTED_GID": fmt.Sprint(user.GID), "EXPECTED_NETNS": netns, "SETUP_FILTERS": setupFilters,
		},
	}, true
}

func TestRootNamespaceAttrsHighIDs(t *testing.T) {
	user := ns.User{UID: 1 << 31, GID: 1000}
	attrs, err := ns.RootAttrs(user, syscall.CLONE_NEWUSER)
	if strconv.IntSize == 32 {
		if err == nil {
			t.Fatal("accepted a UID too large for a signed 32-bit mapping")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := attrs.UidMappings[0].HostID; int64(got) != int64(user.UID) {
		t.Fatalf("mapped UID = %d, want %d", got, user.UID)
	}
}

// TestModelEndpointFixture serves the model catalog from the container's network namespace.
func TestModelEndpointFixture(t *testing.T) {
	if os.Getenv("QWEN_TEST_MODEL_ENDPOINT") != "1" {
		return
	}
	var authorization string
	if key := os.Getenv("CODE_BOX_TEST_MODEL_KEY"); key != "" {
		authorization = "Bearer " + key
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != authorization {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"model-z"},{"id":"model-a"}]}`)
	}))
	defer server.Close()
	fmt.Println(server.URL + "/v1")
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
}

func testModelEndpoint(t *testing.T, namespace ns.NetNS, key string) string {
	t.Helper()
	cmd := exec.Command("/proc/self/exe", "-test.run=^TestModelEndpointFixture$")
	cmd.Env = append(os.Environ(), "QWEN_TEST_MODEL_ENDPOINT=1", "CODE_BOX_TEST_MODEL_KEY="+key)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := namespace.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = input.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("model endpoint fixture: %v", err)
		}
	})
	address, err := bufio.NewReader(output).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(address, "\n")
}

const (
	testWorkloadFlag = "--test-workload"
	testWorkloadFD   = 3
)

func testWorkloadCommand() []string {
	return []string{sandboxLauncherPath.String(), testWorkloadFlag}
}

func testWorkloadInput(t *testing.T, workload []string) *os.File {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "workload")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	args := mapSlice(workload, func(arg string) request.Argument { return request.Argument(arg) })
	if err := json.NewEncoder(file).Encode(args); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	return file
}

// runTestWorkload exercises PID 1's process supervision with non-Qwen commands.
func runTestWorkload() int {
	syscall.Umask(0o077)
	input := os.NewFile(testWorkloadFD, "test-workload")
	var workload []request.Argument
	err := json.NewDecoder(input).Decode(&workload)
	_ = input.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	command := containerinit.Workload{
		Args: mapSlice(workload, func(arg request.Argument) string { return string(arg) }),
	}
	status, err := command.Run(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if code, ok := process.ExitCode(err); ok {
			return code
		}
		return 1
	}
	return status
}

func testContainerWorkload(t *testing.T, config *crun.CrunConfig, workload []string) {
	t.Helper()
	config.Cmd = testWorkloadCommand()
	setContainerInput(config, testWorkloadInput(t, workload))
}

func setContainerInput(config *crun.CrunConfig, input *os.File) {
	if len(config.Files) == testWorkloadFD {
		config.Files = append(config.Files, input)
	} else {
		config.Files[testWorkloadFD] = input
	}
}

func testContainerInit(t *testing.T, config *crun.CrunConfig, request initconfig.Request, protocol endpoint.Protocol) initconfig.Request {
	t.Helper()
	if _, err := tools.Discover(t.Context()); err != nil {
		t.Skipf("health-check tools unavailable: %v", err)
	}
	canary, err := writeHostCanary(testTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	const entryPoint = "harness.js"
	script := []byte(`#!/usr/bin/node
if (process.argv[2] === "--version") {
  console.log("test harness version");
} else {
  if (process.ppid !== 1) throw new Error("Qwen workload must be a child of container init");
  if (process.env.CODE_BOX_SOCKET_FD !== undefined) throw new Error("entry-point socket variable leaked to the workload");
  if (require("node:os").cpus().length === 0) throw new Error("Qwen workload cannot read CPU information");
  const fs = require("node:fs");
  try {
    fs.readlinkSync("/proc/1/fd/3");
    throw new Error("workload could inspect the init socket");
  } catch (error) {
    if (error.code !== "EACCES" && error.code !== "EPERM") throw error;
  }
  const args = process.argv.slice(2);
  fs.writeFileSync("workload-args", JSON.stringify(args));
  if (process.env.ANTHROPIC_BASE_URL !== undefined) {
    fs.writeFileSync("claude-env", JSON.stringify([process.env.ANTHROPIC_BASE_URL, process.env.ANTHROPIC_AUTH_TOKEN]));
  }
  if (process.env.CODE_BOX_CODEX_API_KEY !== undefined) {
    fs.writeFileSync("codex-key", process.env.CODE_BOX_CODEX_API_KEY);
  }
  if (process.env.ANTHROPIC_API_KEY !== undefined) {
    fs.writeFileSync("qwen-anthropic", JSON.stringify([process.env.ANTHROPIC_BASE_URL, process.env.ANTHROPIC_API_KEY]));
  }
  process.exitCode = Number(process.env.QWEN_TEST_EXIT_CODE || "0");
}
`)
	if request.Session.Selected.Harness == settings.ClaudeCode {
		executable := testTempDir(t).Join(entryPoint)
		if err := os.WriteFile(executable.String(), script, 0o755); err != nil {
			t.Fatal(err)
		}
		config.Mounts[initconfig.InstallPath.Join(entryPoint)] = crun.Mount{Host: utils.Some(executable)}
	} else {
		config.Mounts[initconfig.InstallPath.Join(entryPoint)] = crun.Mount{File: utils.Some(script)}
	}
	request.Session.Canary = canary
	request.Session.EntryPoint = entryPoint
	request.Session.LaunchDevpts, err = terminal.ReadDevPtsFilesystemID()
	if err != nil {
		t.Fatal(err)
	}
	selected := request.Session.Selected
	selected.Protocol = protocol
	selected.URL = testModelEndpoint(t, config.NetNS, selected.APIKey.Or(""))
	if selected.Harness == settings.Codex {
		selected.URL += "?api-version=2026-01-01"
	}
	config.Cmd = []string{sandboxLauncherPath.String()}
	return request
}

func runContainerInit(ctx context.Context, config *crun.CrunConfig, request initconfig.Request) (initconfig.Response, error) {
	response, files, err := containerinit.Entrypoint.Launch(ctx, request, nil, func(ctx context.Context, call entrypoint.Call) error {
		return config.RunEntrypoint(ctx, call)
	})
	for _, file := range files {
		file.Close()
	}
	return response, err
}

func TestContainerPreflight(t *testing.T) {
	config, ready := testCrun(t)
	if !ready {
		return
	}
	for _, test := range []struct {
		name        string
		harness     settings.Harness
		protocol    endpoint.Protocol
		model       utils.Option[string]
		keyless     bool
		dryRun      bool
		terminal    bool
		wantArg     string
		wantFailure bool
		exitCode    int
	}{
		{name: "select-first", wantArg: "--model=model-z"},
		{name: "claude-select-first", harness: settings.ClaudeCode, protocol: endpoint.AnthropicMessages, wantArg: "--model=model-z"},
		{name: "codex-select-first", harness: settings.Codex, protocol: endpoint.OpenAIResponses, wantArg: "--model=model-z"},
		{name: "codex-keyless", harness: settings.Codex, protocol: endpoint.OpenAIResponses, keyless: true, wantArg: "--model=model-z"},
		{name: "qwen-openai-responses", protocol: endpoint.OpenAIResponses, wantArg: "--model=model-z"},
		{name: "qwen-keyless", keyless: true, wantArg: "--model=model-z"},
		{name: "qwen-anthropic-messages", protocol: endpoint.AnthropicMessages, wantArg: "--model=model-z"},
		{name: "workload-exit-status", wantArg: "--model=model-z", exitCode: 23},
		{name: "keep-configured", model: utils.Some("model-a"), wantArg: "--model=model-a"},
		{name: "dry-run", dryRun: true},
		{name: "dry-run-with-terminal", dryRun: true, terminal: true},
		{name: "missing-model", model: utils.Some("missing-model"), wantFailure: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := *config
			config.Mounts = maps.Clone(config.Mounts)
			config.Files = slices.Clone(config.Files)
			config.Environment = maps.Clone(config.Environment)
			config.Environment["QWEN_TEST_EXIT_CODE"] = strconv.Itoa(test.exitCode)
			workspace := testTempDir(t)
			config.Mounts["/workspace"] = crun.Mount{Host: utils.Some(workspace), Writable: true}
			harness := test.harness
			if harness == "" {
				harness = settings.QwenCode
			}
			protocol := test.protocol
			if protocol == "" {
				protocol = endpoint.OpenAIChatCompletions
			}
			key := utils.Some("test-key")
			if test.keyless {
				key = utils.None[string]()
			}
			request := testContainerInit(t, &config, initconfig.Request{
				Session: initconfig.Session{Selected: &settings.Sandbox{
					Harness: harness, Model: test.model, APIKey: key,
				}}, DryRun: test.dryRun,
			}, protocol)
			if harness == settings.QwenCode && test.keyless {
				request.Session.Selected.URL += "?api-version=2026-01-01"
			}
			if test.terminal {
				_, slave := testCrunPTY(t)
				config.Files[0] = slave
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			response, err := runContainerInit(ctx, &config, request)
			if (err != nil) != test.wantFailure {
				t.Fatalf("run container = %v, want failure = %t", err, test.wantFailure)
			}
			if err == nil && response.ExitCode != test.exitCode {
				t.Fatalf("workload exit code = %d, want %d", response.ExitCode, test.exitCode)
			}
			data, err := workspace.Join("workload-args").ReadFile()
			if test.wantArg == "" {
				if !os.IsNotExist(err) {
					t.Fatalf("workload wrote %q, read error = %v", data, err)
				}
			} else {
				var flags []string
				if err != nil || json.Unmarshal(data, &flags) != nil || len(flags) == 0 || flags[0] != test.wantArg {
					t.Fatalf("workload got %q, %v, want %q as its model flag", data, err, test.wantArg)
				}
				switch harness {
				case settings.ClaudeCode:
					if !slices.Contains(flags, "--dangerously-skip-permissions") || !slices.Contains(flags, `{"sandbox":{"enabled":false}}`) {
						t.Fatalf("workload did not receive configured Claude flags: %q", flags)
					}
					data, err := workspace.Join("claude-env").ReadFile()
					var env []string
					expected := []string{strings.TrimSuffix(request.Session.Selected.URL, "/v1"), "test-key"}
					if err != nil || json.Unmarshal(data, &env) != nil || !slices.Equal(env, expected) {
						t.Fatalf("workload got Claude settings %q, %v, want %q", env, err, expected)
					}
				case settings.Codex:
					base, _, _ := strings.Cut(request.Session.Selected.URL, "?")
					provider := strings.Join(flags, " ")
					if !slices.Contains(flags, "--dangerously-bypass-approvals-and-sandbox") ||
						!slices.Contains(flags, `model_provider="code-box"`) ||
						!strings.Contains(provider, `base_url="`+base+`"`) || !strings.Contains(provider, `wire_api="responses"`) ||
						!strings.Contains(provider, `query_params={"api-version"="2026-01-01"}`) {
						t.Fatalf("workload did not receive configured Codex flags: %q", flags)
					}
					data, err := workspace.Join("codex-key").ReadFile()
					hasEnvKey := strings.Contains(provider, `env_key="CODE_BOX_CODEX_API_KEY"`)
					if test.keyless {
						if hasEnvKey || !os.IsNotExist(err) {
							t.Fatalf("keyless Codex workload received credential settings: %q, %v", flags, err)
						}
					} else if !hasEnvKey || err != nil || string(data) != "test-key" {
						t.Fatalf("workload did not receive the Codex API key: %v", err)
					}
				case settings.QwenCode:
					if !slices.Contains(flags, "--approval-mode=yolo") || !slices.Contains(flags, "--sandbox=false") {
						t.Fatalf("workload did not receive configured Qwen flags: %q", flags)
					}
					if protocol == endpoint.AnthropicMessages {
						data, err := workspace.Join("qwen-anthropic").ReadFile()
						var env []string
						expected := []string{strings.TrimSuffix(request.Session.Selected.URL, "/v1"), "test-key"}
						if !slices.Contains(flags, "anthropic") || err != nil || json.Unmarshal(data, &env) != nil || !slices.Equal(env, expected) {
							t.Fatalf("workload did not receive Qwen Anthropic settings: %q, %v", flags, err)
						}
					} else {
						expected := "openai"
						if protocol == endpoint.OpenAIResponses {
							expected = "openai-responses"
						}
						key := request.Session.Selected.APIKey.Or("missing")
						if !slices.Contains(flags, "--openai-api-key="+key) || !slices.Contains(flags, expected) ||
							!slices.Contains(flags, request.Session.Selected.URL) {
							t.Fatalf("workload did not receive Qwen OpenAI settings: %q", flags)
						}
					}
				}
			}
		})
	}
}

func TestCrunRunRequiresSetupUID(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires a nonzero effective UID")
	}
	config := &crun.CrunConfig{Crun: "/missing-crun", Cmd: []string{"/usr/bin/true"}}
	err := config.Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "requires effective UID 0 in the setup user namespace") {
		t.Fatalf("expected a setup UID error, got %v", err)
	}
}

func TestCrunWorkloadExitStatus(t *testing.T) {
	config, ready := testCrun(t)
	if !ready {
		return
	}
	for _, test := range []struct {
		name, command string
		want          int
	}{
		{name: "success", command: "exit 0"},
		{name: "failure", command: "exit 23", want: 23},
		{name: "signal", command: "kill -TERM $$", want: 143},
		{name: "forwarded signal", command: `trap 'exit 42' TERM; kill -TERM 1; while :; do sleep 0.01; done`, want: 42},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := []string{"/bin/bash", "-c", test.command}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			testContainerWorkload(t, config, cmd)
			err := config.Run(ctx)
			if test.want == 0 {
				if err != nil {
					t.Fatalf("successful process returned %v", err)
				}
				return
			}
			if code, ok := process.ExitCode(err); !ok || code != test.want {
				t.Fatalf("expected exit code %d, got %v", test.want, err)
			}
		})
	}
}

func TestCrunInitErrorReportsContainerOrigin(t *testing.T) {
	config, ready := testCrun(t)
	if !ready {
		return
	}
	stderr, err := os.Create(testTempDir(t).Join("stderr").String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stderr.Close() })
	config.Files[2] = stderr
	request := testContainerInit(t, config, initconfig.Request{Session: initconfig.Session{
		Selected: &settings.Sandbox{
			Harness: settings.QwenCode, Model: utils.Some("missing-model"), APIKey: utils.Some("test-key"),
		},
	}}, endpoint.OpenAIChatCompletions)
	if _, err := runContainerInit(t.Context(), config, request); err == nil {
		t.Fatal("container accepted a missing model")
	}
	output, err := os.ReadFile(stderr.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), "origin=container ") || !strings.Contains(string(output), `configured model "missing-model" is missing`) {
		t.Fatalf("container error log missing its origin or cause: %s", output)
	}
	if strings.Contains(string(output), "test harness version") {
		t.Fatalf("startup probe ran before model validation: %s", output)
	}
}

func TestCrunSandboxAndStdio(t *testing.T) {
	config, ready := testCrun(t)
	if !ready {
		return
	}
	workspace := config.Mounts["/workspace"].Host.OrPanic("missing workspace host path")
	private := workspace.Join(".git")
	if _, err := private.MkdirAll(0o700); err != nil {
		t.Fatal(err)
	}
	config.Mounts["/workspace/.git"] = crun.Mount{Host: utils.Some(private)}
	config.Mounts["/opt/mount-probe"] = crun.Mount{Host: utils.Some(private)}
	config.Environment["HOME"] = "/workspace"
	hostConfig := testTempDir(t).Join("host, config")
	if err := os.WriteFile(hostConfig.String(), []byte("read-only configuration"), 0o600); err != nil {
		t.Fatal(err)
	}
	config.Mounts["/workspace/overlay"] = crun.Mount{Host: utils.Some(hostConfig)}
	config.Mounts["/workspace/inline"] = crun.Mount{File: utils.Some([]byte("inline configuration"))}
	config.Mounts["/workspace/empty"] = crun.Mount{File: utils.Some([]byte{}), Writable: true}
	config.Mounts["/etc/writable"] = crun.Mount{File: utils.Some([]byte("generated")), Writable: true}
	config.Mounts["/dev/net/probe"] = crun.Mount{Host: utils.Some[utils.AbsPath]("/dev/null"), Writable: true}

	newStream := func(name string) *os.File {
		t.Helper()
		file, err := os.Create(workspace.Join(name).String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = file.Close() })
		return file
	}
	input, output, diagnostics := newStream("stdin"), newStream("stdout"), newStream("stderr")
	extra := newStream("fd4")
	for file, contents := range map[*os.File]string{input: "input\n", extra: "extra\n"} {
		if _, err := file.WriteString(contents); err != nil {
			t.Fatal(err)
		}
		if _, err := file.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
	}
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	config.Environment["EXPECTED_HOSTNAME"] = hostname
	cmd := []string{"/bin/bash", "-ec", `
[[ $(id -u) == "$EXPECTED_UID" && $(id -g) == "$EXPECTED_GID" ]]
[[ /proc/$$/fd/0 -ef /workspace/stdin && /proc/$$/fd/1 -ef /workspace/stdout && /proc/$$/fd/2 -ef /workspace/stderr ]]
[[ $(readlink /proc/self/ns/net) == "$EXPECTED_NETNS" ]]
[[ -d /sys/devices ]]
[[ $PPID == 1 ]]
grep -zFxq -- --test-workload /proc/1/cmdline
printf 'sandbox data' > "$HOME/home-probe"
[[ $(hostname) == "$EXPECTED_HOSTNAME" ]]
[[ $(umask) == 0077 ]]
grep -q $'^NoNewPrivs:\t1$' /proc/self/status
grep -q $'^Seccomp:\t2$' /proc/self/status
(( $(awk '$1 == "Seccomp_filters:" {print $2}' /proc/self/status) > SETUP_FILTERS ))
[[ $(grep -c $'^Cap[[:alpha:]]\{3\}:\t0000000000000000$' /proc/self/status) == 5 ]]
ping_range=/proc/sys/net/ipv4/ping_group_range
outer_value=$(cat "$ping_range")
if { printf '%s\n' "$outer_value" > "$ping_range"; } 2>/dev/null; then
    echo "workload can write outer namespace ping_group_range" >&2
    exit 1
fi
unshare --user --map-root-user --net /bin/bash -ec '
    gid=$(id -g)
    printf "%s %s\n" "$gid" "$gid" > "$1"
    read -r low high < "$1"
    [[ $low == "$gid" && $high == "$gid" ]]
' ping-probe "$ping_range"
[[ $(cat "$ping_range") == "$outer_value" ]]
[[ $PWD == /workspace && $(cat overlay) == "read-only configuration" ]]
[[ $(cat inline) == "inline configuration" && -f empty && ! -s empty ]]
printf writable > empty
[[ $(cat empty) == writable ]]
[[ -f /etc/hosts && -f /etc/hostname && -f /etc/passwd && -f /etc/group && -f /etc/resolv.conf ]]
[[ $(cat /etc/writable) == generated ]]
printf updated > /etc/writable
[[ $(cat /etc/writable) == updated ]]
[[ -d /opt/mount-probe ]]
[[ -c /dev/net/probe ]]
printf probe > /dev/net/probe
if touch /etc/write-probe 2>/dev/null || touch /workspace/.git/write-probe 2>/dev/null; then exit 1; fi
if (printf probe > /etc/hosts) 2>/dev/null; then exit 1; fi
if (printf probe > overlay) 2>/dev/null; then exit 1; fi
if (printf probe > inline) 2>/dev/null; then exit 1; fi
touch /tmp/write-probe /run/write-probe /dev/shm/write-probe /workspace/result
read -r line
read -r extra <&4
[[ $extra == extra ]]
printf '%s' "$line"
printf diagnostic >&2
`}
	config.Files = []*os.File{input, output, diagnostics}
	testContainerWorkload(t, config, cmd)
	config.Files = append(config.Files, extra)
	if err := config.Run(t.Context()); err != nil {
		data, _ := os.ReadFile(diagnostics.Name())
		t.Fatalf("run crun: %v\n%s", err, data)
	}
	if data, err := os.ReadFile(output.Name()); err != nil || string(data) != "input" {
		t.Errorf("workload stdout = %q, %v, want input", data, err)
	}
	if data, err := os.ReadFile(diagnostics.Name()); err != nil || string(data) != "diagnostic" {
		t.Errorf("workload stderr = %q, %v, want diagnostic", data, err)
	}
	if data, err := workspace.Join("home-probe").ReadFile(); err != nil || string(data) != "sandbox data" {
		t.Fatalf("sandbox home write did not persist: %q, %v", data, err)
	}
	result, err := workspace.Join("result").Lstat()
	if err != nil {
		t.Fatal(err)
	}
	if stat := result.Sys().(*syscall.Stat_t); stat.Uid != 0 || stat.Gid != 0 {
		t.Fatalf("workspace write owner in setup namespace = %d:%d, want 0:0", stat.Uid, stat.Gid)
	}

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[1])
	socket := os.NewFile(uintptr(fds[0]), "test socket")
	defer socket.Close()
	files := config.Files
	for fd := range files {
		config.Files = slices.Clone(files)
		config.Files[fd] = socket
		want := fmt.Sprintf("verify fd %d: socket descriptors are unsupported", fd)
		if err := config.Run(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("run with socket on fd %d = %v, want %q", fd, err, want)
		}
	}
}

func TestCrunWithPartialStdio(t *testing.T) {
	config, ready := testCrun(t)
	if !ready {
		return
	}
	output, err := os.Create(testTempDir(t).Join("stdout").String())
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	config.Files = []*os.File{config.Files[0], output}
	config.Cmd = []string{"/bin/bash", "-ec", `printf diagnostic >&2; printf output`}
	if err := config.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(output.Name()); err != nil || string(data) != "output" {
		t.Fatalf("stdout = %q, %v", data, err)
	}
}

func TestSandboxOffline(t *testing.T) {
	runtime, ready := testCrun(t)
	if !ready {
		return
	}
	username := testUsername(t, runtime.User)
	config := &sandbox.Config{
		Home:             "/workspace",
		WorkingDirectory: "/workspace",
		HostTools:        tools.Tools{Crun: runtime.Crun, Pasta: "/missing-pasta"},
		User:             runtime.User,
		Username:         username,
		ExtraMounts:      map[utils.AbsPath]crun.Mount{"/workspace": runtime.Mounts["/workspace"]},
		Files:            []*os.File{os.Stdin, os.Stdout, os.Stderr},
	}
	_, tunErr := os.Stat("/dev/net/tun")
	if tunErr != nil && !os.IsNotExist(tunErr) {
		t.Fatal(tunErr)
	}
	launcherCgroupNS, err := os.Readlink("/proc/self/ns/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	cmd := []string{"/bin/bash", "-ec", `
[[ $USER == "$2" && $LOGNAME == "$2" && $(id -un) == "$2" && $(id -gn) == "$2" ]]
[[ $(readlink /proc/self/ns/cgroup) != "$3" ]]
if [[ -f /sys/fs/cgroup/cgroup.controllers ]]; then
    [[ $(cat /proc/self/cgroup) == 0::/ ]]
    [[ $(stat -f -c %T /sys/fs/cgroup) == cgroup2fs ]]
fi
[[ $(awk -F: 'NR > 2 {gsub(/ /, "", $1); print $1}' /proc/net/dev) == lo ]]
grep -q '127\.0\.0\.1' /proc/net/fib_trie
if [[ $1 == true ]]; then [[ -c /dev/net/tun ]]; else [[ ! -e /dev/net/tun ]]; fi
[[ -r /etc/resolv.conf ]]
if grep -q '^nameserver' /etc/resolv.conf; then exit 1; fi
`, "offline-probe", strconv.FormatBool(tunErr == nil), string(username), launcherCgroupNS}
	if err := config.Run(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
}

func TestCrunCancellationRemovesContainer(t *testing.T) {
	config, ready := testCrun(t)
	if !ready {
		return
	}
	for _, test := range []struct{ name, prefix string }{
		{name: "terminates on SIGTERM"},
		{name: "requires forced deletion", prefix: "trap '' TERM; "},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			config := *config
			workspace := testTempDir(t)
			config.Mounts = maps.Clone(config.Mounts)
			config.Mounts["/workspace"] = crun.Mount{Host: utils.Some(workspace), Writable: true}
			ready := workspace.Join("ready")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var bundle string
			var pid int
			cmd := []string{"/bin/bash", "-c", test.prefix + "touch ready; exec sleep 30"}
			testContainerWorkload(t, &config, cmd)
			err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				s.SpawnBg(func() error {
					for {
						if _, err := ready.Lstat(); err == nil {
							break
						} else if !os.IsNotExist(err) {
							return err
						}
						if err := utils.Sleep(ctx, 10*time.Millisecond); err != nil {
							return err
						}
					}
					var err error
					bundle, pid, err = findCrunState(workspace)
					if err != nil {
						return fmt.Errorf("findCrunState(%s): %w", workspace, err)
					}
					if _, err := os.Stat(filepath.Join(bundle, "rootfs", "etc", "hosts")); err != nil {
						return fmt.Errorf("Stat(bundle rootfs/etc/hosts): %w", err)
					}
					cancel()
					return nil
				})
				return config.Run(ctx)
			})
			if !errors.Is(err, context.Canceled) || pid <= 0 {
				t.Fatalf("unexpected cancellation: %v, workload PID %d", err, pid)
			}
			if _, err := os.Stat(bundle); !os.IsNotExist(err) {
				t.Errorf("OCI bundle %s still exists: %v", bundle, err)
			}
			// Forced deletion sends SIGKILL. The host can finish reaping PID 1
			// shortly after crun has removed its runtime state.
			reapDeadline := time.Now().Add(time.Second)
			for {
				err := unix.Kill(pid, 0)
				if errors.Is(err, unix.ESRCH) {
					break
				}
				if err != nil || time.Now().After(reapDeadline) {
					t.Fatalf("container init %d did not disappear: %v", pid, err)
				}
				if err := utils.Sleep(t.Context(), 10*time.Millisecond); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// findCrunState identifies the test container by its unique workspace mount.
func findCrunState(workspace utils.AbsPath) (string, int, error) {
	paths, err := filepath.Glob("/tmp/code-box-crun-*/state/*/status")
	if err != nil {
		return "", 0, err
	}
	for _, path := range paths {
		bundle := filepath.Join(filepath.Dir(path), "../..")
		data, err := os.ReadFile(filepath.Join(bundle, "config.json"))
		if os.IsNotExist(err) || os.IsPermission(err) {
			continue
		}
		if err != nil {
			return "", 0, err
		}
		var config specs.Spec
		if err := json.Unmarshal(data, &config); err != nil {
			return "", 0, err
		}
		if !slices.ContainsFunc(config.Mounts, func(m specs.Mount) bool {
			return m.Destination == "/workspace" && m.Source == workspace.String()
		}) {
			continue
		}
		info, err := os.Stat(filepath.Join(bundle, "state"))
		if err != nil {
			return "", 0, err
		}
		if info.Mode().Perm() != 0o700 {
			return "", 0, fmt.Errorf("crun state directory has permissions %04o, want 0700", info.Mode().Perm())
		}
		data, err = os.ReadFile(path)
		if err != nil {
			return "", 0, err
		}
		var state struct{ PID int }
		if err := json.Unmarshal(data, &state); err != nil {
			return "", 0, err
		}
		return bundle, state.PID, nil
	}
	return "", 0, errors.New("no crun state matched the workspace")
}

func testCrunPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	pty, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", pty), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}

func TestCrunInteractiveTerminal(t *testing.T) {
	config, ready := testCrun(t)
	if !ready {
		return
	}
	master, slave := testCrunPTY(t)
	fd := int(master.Fd())
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 31, Col: 97}); err != nil {
		t.Fatal(err)
	}
	original, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	var launchTerminal unix.Stat_t
	if err := unix.Fstat(int(slave.Fd()), &launchTerminal); err != nil {
		t.Fatal(err)
	}
	config.Environment["LAUNCH_TERMINAL_DEVICE"] = strconv.FormatUint(uint64(launchTerminal.Dev), 10)
	config.Environment["LAUNCH_TERMINAL_INODE"] = strconv.FormatUint(launchTerminal.Ino, 10)
	if _, err := master.WriteString("interactive input\n"); err != nil {
		t.Fatal(err)
	}
	config.Files = []*os.File{slave, slave, slave}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run := func(ctx context.Context, args []string) error {
		config.Cmd = testWorkloadCommand()
		setContainerInput(config, testWorkloadInput(t, args))
		return config.Run(ctx)
	}
	cmd := []string{"/bin/bash", "-ec", `
[[ -t 0 && -t 1 && -t 2 ]]
[[ /proc/1/fd/0 -ef /proc/1/fd/1 && /proc/1/fd/0 -ef /proc/1/fd/2 ]]
[[ $(stat -Lc %d /proc/1/fd/0) == "$LAUNCH_TERMINAL_DEVICE" ]]
[[ $(stat -Lc %i /proc/1/fd/0) != "$LAUNCH_TERMINAL_INODE" ]]
pts_device=$(stat -Lc %d /dev/pts)
[[ $pts_device != "$LAUNCH_TERMINAL_DEVICE" ]]
[[ $(stat -Lc %d "/proc/$$/fd/0") == "$pts_device" ]]
[[ /dev/ptmx -ef /dev/pts/ptmx ]]
[[ ! -e /proc/$$/fd/3 ]]
[[ $1 == $'\xff raw argument' ]]
read -r _ _ _ _ pgrp _ _ foreground _ < "/proc/$$/stat"
[[ $pgrp == "$foreground" ]]
read -r line
[[ $(stty size) == "31 97" ]]
touch resize-ready
for ((i=0;i<200;i++)); do
    [[ $(stty size) == "33 101" ]] && break
    sleep .01
done
[[ $(stty size) == "33 101" ]]
printf '%s' "$line" > result
`, "pty-probe", "\xff raw argument"}
	workspace := config.Mounts["/workspace"].Host.OrPanic("missing workspace host path")
	if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.Spawn(func() error {
			for {
				if _, err := os.Stat(workspace.Join("resize-ready").String()); err == nil {
					break
				} else if !os.IsNotExist(err) {
					return err
				}
				if err := utils.Sleep(ctx, 10*time.Millisecond); err != nil {
					return err
				}
			}
			if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 33, Col: 101}); err != nil {
				return err
			}
			return unix.Kill(os.Getpid(), unix.SIGWINCH)
		})
		return run(ctx, cmd)
	}); err != nil {
		var data [4096]byte
		if poll, _ := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0); poll > 0 {
			n, _ := unix.Read(fd, data[:])
			if n > 0 {
				t.Logf("terminal output: %s", data[:n])
			}
		}
		t.Fatal(err)
	}
	if restored, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS); err != nil || *restored != *original {
		t.Fatalf("launch terminal mode was not restored: %v, %v", restored, err)
	}
	if data, err := config.Mounts["/workspace"].Host.OrPanic("missing workspace host path").Join("result").ReadFile(); err != nil || string(data) != "interactive input" {
		t.Fatalf("interactive input = %q, %v", data, err)
	}

	output, err := os.Create(testTempDir(t).Join("redirected-stdout").String())
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	if _, err := master.WriteString("redirected input\n"); err != nil {
		t.Fatal(err)
	}
	config.Files = []*os.File{slave, output, slave}
	if err := run(ctx, []string{"/bin/bash", "-ec", `
[[ -t 0 && -f /proc/$$/fd/1 && -t 2 ]]
[[ /proc/$$/fd/0 -ef /proc/$$/fd/2 ]]
[[ /proc/1/fd/0 -ef /proc/1/fd/2 && /proc/1/fd/1 -ef /proc/$$/fd/1 ]]
[[ $(stat -Lc %d /proc/1/fd/0) == "$LAUNCH_TERMINAL_DEVICE" ]]
[[ $(stat -Lc %i /proc/1/fd/0) != "$LAUNCH_TERMINAL_INODE" ]]
pts_device=$(stat -Lc %d /dev/pts)
[[ $pts_device != "$LAUNCH_TERMINAL_DEVICE" ]]
[[ $(stat -Lc %d "/proc/$$/fd/0") == "$pts_device" ]]
[[ ! -e /proc/$$/fd/4 ]]
read -r line
printf '%s' "$line"
printf 'terminal diagnostic\n' >&2
`}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(output.Name()); err != nil || string(data) != "redirected input" {
		t.Fatalf("redirected stdout = %q, %v", data, err)
	}
	config.Files[0], config.Files[2] = output, output
	config.Files = append(config.Files, slave)
	if err := config.Run(ctx); err == nil || !strings.Contains(err.Error(), "terminal fd 4 above stderr") {
		t.Fatalf("run with terminal on fd 4 = %v, want rejection", err)
	}
}

func TestCrunInitReapsOrphan(t *testing.T) {
	config, ready := testCrun(t)
	if !ready {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := []string{"/bin/bash", "-ec", `
orphan=$(bash -c 'bash -c "while [[ ! -e /workspace/release ]]; do sleep 0.01; done" </dev/null >/dev/null 2>&1 & echo "$!"')
grep -q $'^PPid:\t1$' "/proc/$orphan/status"
touch /workspace/release
while [[ -e "/proc/$orphan" ]]; do sleep 0.01; done
`}
	testContainerWorkload(t, config, cmd)
	if err := config.Run(ctx); err != nil {
		t.Fatalf("orphan was not adopted and reaped: %v", err)
	}
}
