package testenv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/davidvanlaatum/inventree-mcp/internal/buildinfo"
	"github.com/davidvanlaatum/inventree-mcp/internal/inventree"
	"github.com/moby/moby/api/types/container"
	dockernetwork "github.com/moby/moby/api/types/network"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	DefaultInvenTreeImage = "inventree/inventree:" + buildinfo.PinnedInvenTreeVersion
	DefaultAPIVersion     = buildinfo.PinnedInvenTreeAPIVersion
	DefaultVersion        = buildinfo.PinnedInvenTreeVersion

	EnvSkipDocker = "INVENTREE_TEST_SKIP_DOCKER"
)

const (
	defaultStartupTimeout = 10 * time.Minute
	cleanupTimeout        = 30 * time.Second
)

const (
	workerDiagnosticsLogTail = 20
	workerDiagnosticsLogMax  = 64 * 1024
)

// workerHealthProbeTimeout, workerHealthPollInterval, and
// workerDiagnosticsTimeout are vars rather than consts so tests can shrink
// them and exercise probe-timeout and retry behavior deterministically
// without waiting on real Docker-scale durations.
var (
	// workerHealthProbeTimeout bounds a single `invoke worker-health` exec so a
	// Docker daemon stall under CI load cannot consume the whole startup
	// deadline; the outer loop still respects the caller's overall context.
	workerHealthProbeTimeout = 10 * time.Second
	workerHealthPollInterval = 250 * time.Millisecond
	workerDiagnosticsTimeout = 5 * time.Second
)

const (
	defaultPostgresImage = "postgres:17"
	defaultRedisImage    = "redis:7-alpine"
	defaultWebPort       = "8000/tcp"
	defaultMediaRoot     = "/home/inventree/data/media"
	defaultDBName        = "inventree"
	defaultDBUser        = "inventree"
	defaultDBPassword    = "inventree-test-password"
	defaultAdminUser     = "admin"
	defaultAdminEmail    = "admin@example.test"
	defaultAdminPassword = "inventree-test-admin-password"
	defaultTokenName     = "inventree-mcp-test"
)

type Options struct {
	Image              string
	ExpectedVersion    string
	ExpectedAPIVersion string
	StartupTimeout     time.Duration
	HTTPClient         *http.Client
	// StartWorker adds the pinned InvenTree background-worker process to the
	// otherwise web-only stack. It is opt-in because most client integration
	// tests exercise synchronous API behavior and do not need the extra process.
	StartWorker bool
	// ContainerLogf receives stdout and stderr lines from started containers.
	// Start serializes calls so callbacks do not need to be concurrency-safe.
	ContainerLogf func(container string, stream string, line string)
}

type Environment struct {
	BaseURL    string
	Token      string
	Image      string
	Version    string
	APIVersion string

	containers []testcontainers.Container
	network    *testcontainers.DockerNetwork
	httpClient *http.Client
	logCancel  context.CancelFunc
}

// CleanupFunc tears down a started test environment with a bounded timeout.
type CleanupFunc func() error

type versionResponse struct {
	Version struct {
		Server string `json:"server"`
		API    int    `json:"api"`
	} `json:"version"`
}

type tokenResponse struct {
	Token string `json:"token"`
}

func DefaultOptions() Options {
	return Options{
		Image:              DefaultInvenTreeImage,
		ExpectedVersion:    DefaultVersion,
		ExpectedAPIVersion: DefaultAPIVersion,
		StartupTimeout:     defaultStartupTimeout,
	}
}

// DefaultTestOptions returns default options with container logs forwarded to tb.
func DefaultTestOptions(tb testing.TB) Options {
	tb.Helper()
	opts := DefaultOptions()
	opts.ContainerLogf = filteredContainerLogf(func(format string, args ...any) {
		tb.Helper()
		tb.Logf(format, args...)
	})
	return opts
}

func filteredContainerLogf(logf func(format string, args ...any)) func(container string, stream string, line string) {
	if logf == nil {
		return nil
	}
	migrationsComplete := false
	skipNextStatement := false
	droppedLogs := 0
	return func(container string, stream string, line string) {
		if !migrationsComplete && stream == "stdout" && strings.Contains(line, "database migrations completed") {
			migrationsComplete = true
		}
		if !migrationsComplete && container == "postgres" && stream == "stderr" {
			if strings.Contains(line, "ERROR:") {
				skipNextStatement = true
				droppedLogs++
				return
			}
			if skipNextStatement {
				droppedLogs++
				skipNextStatement = false
				return
			}
		}
		skipNextStatement = false
		if strings.Contains(line, "Could not detect git information.") {
			return
		}
		if droppedLogs > 0 {
			logf("Dropped %d migration error logs", droppedLogs)
			droppedLogs = 0
		}
		logf("container[%s][%s] %s", container, stream, line)
	}
}

// CleanupForTest wraps cleanup so it can be passed directly to testing.T.Cleanup.
func CleanupForTest(tb testing.TB, cleanup CleanupFunc) func() {
	tb.Helper()
	return func() {
		tb.Helper()
		if cleanup == nil {
			return
		}
		if err := cleanup(); err != nil {
			tb.Errorf("clean up InvenTree test environment: %v", err)
		}
	}
}

func SkipDocker(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	value := strings.TrimSpace(strings.ToLower(getenv(EnvSkipDocker)))
	return value == "1" || value == "true" || value == "yes"
}

func ValidateOptions(opts Options) error {
	var errs []error

	if opts.Image == "" {
		errs = append(errs, errors.New("InvenTree image is required"))
	} else if err := validateExplicitImageTag(opts.Image); err != nil {
		errs = append(errs, err)
	}
	if opts.ExpectedVersion == "" {
		errs = append(errs, errors.New("expected InvenTree version is required"))
	}
	if opts.ExpectedAPIVersion == "" {
		errs = append(errs, errors.New("expected InvenTree API version is required"))
	}
	if opts.StartupTimeout < 0 {
		errs = append(errs, errors.New("startup timeout must not be negative"))
	}

	return errors.Join(errs...)
}

func Start(ctx context.Context, opts Options) (*Environment, CleanupFunc, error) {
	if opts.Image == "" {
		opts.Image = DefaultInvenTreeImage
	}
	if opts.ExpectedVersion == "" {
		opts.ExpectedVersion = DefaultVersion
	}
	if opts.ExpectedAPIVersion == "" {
		opts.ExpectedAPIVersion = DefaultAPIVersion
	}
	if opts.StartupTimeout == 0 {
		opts.StartupTimeout = defaultStartupTimeout
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = http.DefaultClient
	}
	containerLogf := synchronizedContainerLogf(opts.ContainerLogf)
	if err := ValidateOptions(opts); err != nil {
		return nil, nil, err
	}

	startupCtx, cancelStartup := context.WithTimeout(ctx, opts.StartupTimeout)
	defer cancelStartup()
	logCtx, cancelLogs := context.WithCancel(context.Background())

	env := &Environment{Image: opts.Image, httpClient: opts.HTTPClient, logCancel: cancelLogs}
	secretKey, err := newTestSecretKey()
	if err != nil {
		return nil, nil, fmt.Errorf("create InvenTree test secret key: %w", err)
	}
	var started bool
	defer func() {
		if !started {
			_ = closeWithTimeout(env)
		}
	}()

	nw, err := tcnetwork.New(startupCtx, tcnetwork.WithDriver("bridge"))
	if err != nil {
		return nil, nil, fmt.Errorf("create InvenTree test network: %w", err)
	}
	env.network = nw

	postgresOpts := []testcontainers.ContainerCustomizer{
		postgres.WithDatabase(defaultDBName),
		postgres.WithUsername(defaultDBUser),
		postgres.WithPassword(defaultDBPassword),
		testcontainers.WithAdditionalWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60 * time.Second)),
		testcontainers.WithHostConfigModifier(loopbackPortBinding("5432/tcp")),
		tcnetwork.WithNetwork([]string{"inventree-db"}, nw),
	}
	pg, err := postgres.Run(startupCtx, defaultPostgresImage, postgresOpts...)
	if err != nil {
		return nil, nil, fmt.Errorf("start InvenTree postgres: %w", err)
	}
	env.containers = append(env.containers, pg)
	if err := startContainerLogProducer(logCtx, pg, "postgres", containerLogf); err != nil {
		return nil, nil, fmt.Errorf("start InvenTree postgres log forwarding: %w", err)
	}
	dbHost, err := pg.ContainerIP(startupCtx)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve InvenTree postgres IP: %w", err)
	}

	redisOpts := []testcontainers.ContainerCustomizer{
		tcnetwork.WithNetwork([]string{"inventree-cache"}, nw),
		testcontainers.WithHostConfigModifier(loopbackPortBinding("6379/tcp")),
		testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections").WithStartupTimeout(30 * time.Second)),
	}
	redis, err := testcontainers.Run(startupCtx, defaultRedisImage, redisOpts...)
	if err != nil {
		return nil, nil, fmt.Errorf("start InvenTree redis: %w", err)
	}
	env.containers = append(env.containers, redis)
	if err := startContainerLogProducer(logCtx, redis, "redis", containerLogf); err != nil {
		return nil, nil, fmt.Errorf("start InvenTree redis log forwarding: %w", err)
	}
	cacheHost, err := redis.ContainerIP(startupCtx)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve InvenTree redis IP: %w", err)
	}

	serverOpts := []testcontainers.ContainerCustomizer{
		tcnetwork.WithNetwork([]string{"inventree-server"}, nw),
		// Anonymous storage belongs to this stack and is removed on teardown.
		// The worker must see the same files for upstream housekeeping.
		testcontainers.WithMounts(testcontainers.VolumeMount("", defaultMediaRoot)),
		testcontainers.WithEnv(inventreeContainerEnv(dbHost, cacheHost, secretKey)),
		// The release image already contains its dependencies. Migrate the fresh
		// database directly so update cannot collect plugin assets before tables exist.
		testcontainers.WithCmd(
			"sh",
			"-c",
			"invoke migrate && exec gunicorn -c ./gunicorn.conf.py InvenTree.wsgi -b ${INVENTREE_WEB_ADDR}:${INVENTREE_WEB_PORT} --chdir ${INVENTREE_BACKEND_DIR}/InvenTree",
		),
		testcontainers.WithExposedPorts(defaultWebPort),
		testcontainers.WithHostConfigModifier(loopbackPortBinding(defaultWebPort)),
		testcontainers.WithWaitStrategyAndDeadline(
			opts.StartupTimeout, wait.ForHTTP("/api/version/").
				WithPort(defaultWebPort).
				WithStatusCodeMatcher(
					func(status int) bool {
						return status == http.StatusOK || status == http.StatusUnauthorized || status == http.StatusForbidden
					},
				).
				WithStartupTimeout(opts.StartupTimeout),
		),
	}
	server, err := testcontainers.Run(startupCtx, opts.Image, serverOpts...)
	if err != nil {
		return nil, nil, fmt.Errorf("start InvenTree server: %w", err)
	}
	env.containers = append(env.containers, server)
	if err := startContainerLogProducer(logCtx, server, "inventree", containerLogf); err != nil {
		return nil, nil, fmt.Errorf("start InvenTree server log forwarding: %w", err)
	}

	baseURL, err := server.PortEndpoint(startupCtx, defaultWebPort, "http")
	if err != nil {
		return nil, nil, fmt.Errorf("resolve InvenTree endpoint: %w", err)
	}
	env.BaseURL = strings.TrimRight(baseURL, "/")

	version, err := fetchVersion(startupCtx, opts.HTTPClient, env.BaseURL, defaultAdminUser, defaultAdminPassword)
	if err != nil {
		return nil, nil, err
	}
	apiVersion := fmt.Sprintf("%d", version.Version.API)
	if version.Version.Server != opts.ExpectedVersion || apiVersion != opts.ExpectedAPIVersion {
		return nil, nil, fmt.Errorf(
			"InvenTree runtime version mismatch: got version %q API %q, want version %q API %q",
			version.Version.Server,
			apiVersion,
			opts.ExpectedVersion,
			opts.ExpectedAPIVersion,
		)
	}
	env.Version = version.Version.Server
	env.APIVersion = apiVersion

	token, err := createToken(startupCtx, opts.HTTPClient, env.BaseURL, defaultAdminUser, defaultAdminPassword)
	if err != nil {
		return nil, nil, err
	}
	env.Token = token

	if err := proveToken(startupCtx, env.BaseURL, token, opts.HTTPClient); err != nil {
		return nil, nil, err
	}

	if opts.StartWorker {
		workerOpts := []testcontainers.ContainerCustomizer{
			testcontainers.WithConfigModifier(func(config *container.Config) {
				// The worker shares the server network namespace and does not need
				// the image's web port exposed or published on the host.
				config.ExposedPorts = nil
			}),
			testcontainers.WithHostConfigModifier(func(hostConfig *container.HostConfig) {
				hostConfig.NetworkMode = container.NetworkMode("container:" + server.GetContainerID())
				hostConfig.VolumesFrom = []string{server.GetContainerID() + ":rw"}
			}),
			testcontainers.WithEnv(inventreeContainerEnv(dbHost, cacheHost, secretKey)),
			testcontainers.WithCmd("sh", "-c", "exec invoke worker"),
		}
		worker, err := testcontainers.Run(startupCtx, opts.Image, workerOpts...)
		if err != nil {
			return nil, nil, fmt.Errorf("start InvenTree worker: %w", err)
		}
		env.containers = append(env.containers, worker)
		if err := startContainerLogProducer(logCtx, worker, "inventree-worker", containerLogf); err != nil {
			return nil, nil, fmt.Errorf("start InvenTree worker log forwarding: %w", err)
		}
		if err := waitForWorker(startupCtx, worker); err != nil {
			return nil, nil, fmt.Errorf("wait for InvenTree worker: %w", err)
		}
	}

	started = true
	return env, func() error {
		return closeWithTimeout(env)
	}, nil
}

func (e *Environment) Close(ctx context.Context) error {
	var errs []error
	if e.logCancel != nil {
		e.logCancel()
	}
	for i := len(e.containers) - 1; i >= 0; i-- {
		if e.containers[i] != nil {
			errs = append(errs, e.containers[i].StopLogProducer())
		}
	}
	for i := len(e.containers) - 1; i >= 0; i-- {
		if e.containers[i] != nil {
			errs = append(errs, e.containers[i].Terminate(ctx))
		}
	}
	if e.network != nil {
		errs = append(errs, e.network.Remove(ctx))
	}
	return errors.Join(errs...)
}

func closeWithTimeout(env *Environment) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	return env.Close(ctx)
}

func loopbackPortBinding(port string) func(*container.HostConfig) {
	return func(hostConfig *container.HostConfig) {
		hostConfig.PortBindings = dockernetwork.PortMap{
			dockernetwork.MustParsePort(port): []dockernetwork.PortBinding{
				{
					HostIP: netip.MustParseAddr("127.0.0.1"),
				},
			},
		}
	}
}

func startContainerLogProducer(
	ctx context.Context,
	c testcontainers.Container,
	name string,
	logf func(container string, stream string, line string),
) error {
	if logf == nil || c == nil {
		return nil
	}
	c.FollowOutput(containerLogConsumer{
		name: name,
		logf: logf,
	})
	return c.StartLogProducer(ctx)
}

func waitForWorker(ctx context.Context, worker testcontainers.Container) error {
	if worker == nil {
		return errors.New("InvenTree worker container is required")
	}
	var lastErr error
	ticker := time.NewTicker(workerHealthPollInterval)
	defer ticker.Stop()
	for {
		lastErr = probeWorkerHealth(ctx, worker)
		if lastErr == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("worker did not become healthy: %w (last error: %v)%s",
				ctx.Err(), lastErr, workerDiagnostics(worker))
		case <-ticker.C:
		}
	}
}

// probeWorkerHealth runs a single bounded health-check exec so a Docker daemon
// stall blocks at most one attempt instead of the entire waitForWorker loop.
func probeWorkerHealth(ctx context.Context, worker testcontainers.Container) error {
	attemptCtx, cancel := context.WithTimeout(ctx, workerHealthProbeTimeout)
	defer cancel()
	code, _, err := worker.Exec(attemptCtx, []string{"invoke", "worker-health"})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("worker-health exited with status %d", code)
	}
	return nil
}

// workerDiagnostics best-effort captures container state and a bounded tail
// of recent logs for the final startup-failure error. Each call gets its own
// independent workerDiagnosticsTimeout budget (rather than the caller's
// already-expired context, or a single shared budget) so a stall in one call
// cannot starve the other.
func workerDiagnostics(worker testcontainers.Container) string {
	var b strings.Builder

	stateCtx, cancelState := context.WithTimeout(context.Background(), workerDiagnosticsTimeout)
	defer cancelState()
	if state, err := worker.State(stateCtx); err != nil {
		fmt.Fprintf(&b, "; worker state unavailable: %v", err)
	} else if state != nil {
		fmt.Fprintf(&b, "; worker state=%s exitCode=%d oomKilled=%t",
			state.Status, state.ExitCode, state.OOMKilled)
	}

	logsCtx, cancelLogs := context.WithTimeout(context.Background(), workerDiagnosticsTimeout)
	defer cancelLogs()
	if tail, err := workerLogTail(logsCtx, worker); err != nil {
		fmt.Fprintf(&b, "; worker logs unavailable: %v", err)
	} else if tail != "" {
		fmt.Fprintf(&b, "; recent worker logs:\n%s", tail)
	}
	return b.String()
}

// workerLogTail returns up to the last workerDiagnosticsLogTail lines of the
// container's combined log stream. Container.Logs has no tail/since option
// and always returns the stream from container start, so this reads to EOF
// (bounded by ctx) while retaining only the most recent workerDiagnosticsLogMax
// bytes in memory, keeping the result an actual tail rather than a head
// truncated to the byte cap.
func workerLogTail(ctx context.Context, worker testcontainers.Container) (string, error) {
	logs, err := worker.Logs(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = logs.Close() }()

	data, err := readTailBounded(logs, workerDiagnosticsLogMax)
	if err != nil && len(data) == 0 {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\r\n"), "\n")
	if len(lines) > workerDiagnosticsLogTail {
		lines = lines[len(lines)-workerDiagnosticsLogTail:]
	}
	return strings.Join(lines, "\n"), nil
}

// readTailBounded reads r to EOF (or until it errors, including context
// cancellation on a context-aware reader) while retaining only the last
// maxBytes read, so an unbounded or still-growing stream cannot exhaust
// memory or the caller's time budget disproportionately to maxBytes.
func readTailBounded(r io.Reader, maxBytes int) ([]byte, error) {
	buf := make([]byte, 0, maxBytes)
	chunk := make([]byte, 32*1024)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			if len(buf) > maxBytes {
				buf = buf[len(buf)-maxBytes:]
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return buf, err
		}
	}
}

func synchronizedContainerLogf(logf func(container string, stream string, line string)) func(
	container string,
	stream string,
	line string,
) {
	if logf == nil {
		return nil
	}
	var mu sync.Mutex
	return func(container string, stream string, line string) {
		mu.Lock()
		defer mu.Unlock()
		logf(container, stream, line)
	}
}

type containerLogConsumer struct {
	name string
	logf func(container string, stream string, line string)
}

func (c containerLogConsumer) Accept(log testcontainers.Log) {
	if c.logf == nil {
		return
	}
	content := strings.TrimRight(string(log.Content), "\r\n")
	if content == "" {
		return
	}
	for _, line := range strings.Split(content, "\n") {
		c.logf(c.name, strings.ToLower(log.LogType), strings.TrimRight(line, "\r"))
	}
}

func newTestSecretKey() (string, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", err
	}
	return hex.EncodeToString(key), nil
}

func inventreeContainerEnv(dbHost string, cacheHost string, secretKey string) map[string]string {
	return map[string]string{
		"INVENTREE_SITE_URL":        "http://localhost:8000",
		"INVENTREE_DEBUG":           "True",
		"INVENTREE_LOG_LEVEL":       "WARNING",
		"INVENTREE_CONSOLE_LOG":     "True",
		"INVENTREE_MEDIA_ROOT":      defaultMediaRoot,
		"INVENTREE_DB_ENGINE":       "postgresql",
		"INVENTREE_DB_NAME":         defaultDBName,
		"INVENTREE_DB_HOST":         dbHost,
		"INVENTREE_DB_PORT":         "5432",
		"INVENTREE_DB_USER":         defaultDBUser,
		"INVENTREE_DB_PASSWORD":     defaultDBPassword,
		"INVENTREE_CACHE_HOST":      cacheHost,
		"INVENTREE_CACHE_PORT":      "6379",
		"INVENTREE_PLUGINS_ENABLED": "False",
		"INVENTREE_AUTO_UPDATE":     "False",
		// The 1.8.0 container's config disables Basic authentication by default.
		// The disposable stack uses it to bootstrap test users and API tokens.
		"INVENTREE_AUTH_METHODS":   `{"basic":true}`,
		"INVENTREE_ADMIN_USER":     defaultAdminUser,
		"INVENTREE_ADMIN_EMAIL":    defaultAdminEmail,
		"INVENTREE_ADMIN_PASSWORD": defaultAdminPassword,
		"INVENTREE_SECRET_KEY":     secretKey,
	}
}

func fetchVersion(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	username string,
	password string,
) (versionResponse, error) {
	var out versionResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/version/", nil)
	if err != nil {
		return out, err
	}
	req.SetBasicAuth(username, password)
	if err := doJSON(client, req, &out); err != nil {
		return out, fmt.Errorf("fetch InvenTree runtime version: %w", err)
	}
	return out, nil
}

func createToken(ctx context.Context, client *http.Client, baseURL string, username string, password string) (
	string,
	error,
) {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		baseURL+"/api/user/me/token/?name="+defaultTokenName,
		nil,
	)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(username, password)
	var out tokenResponse
	if err := doJSON(client, req, &out); err != nil {
		return "", fmt.Errorf("create InvenTree test token: %w", err)
	}
	if out.Token == "" {
		return "", errors.New("create InvenTree test token: empty token")
	}
	return out.Token, nil
}

func proveToken(ctx context.Context, baseURL string, token string, client *http.Client) error {
	invClient, err := inventree.NewClient(
		inventree.Config{
			BaseURL: baseURL,
			Credential: inventree.Credential{
				Scheme: inventree.AuthSchemeToken,
				Token:  token,
			},
			HTTPClient: client,
		},
	)
	if err != nil {
		return err
	}
	req, err := invClient.NewRequest(ctx, http.MethodGet, "/api/user/me/", nil, nil)
	if err != nil {
		return err
	}
	var out map[string]any
	if err := invClient.DoJSON(req, &out); err != nil {
		return fmt.Errorf("validate InvenTree test token: %w", err)
	}
	return nil
}

func doJSON(client *http.Client, req *http.Request, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("%s %s returned %d", req.Method, req.URL.Path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func validateExplicitImageTag(image string) error {
	if strings.Contains(image, "@sha256:") {
		return errors.New("InvenTree image must use a readable version tag, not only a digest")
	}
	slash := strings.LastIndex(image, "/")
	colon := strings.LastIndex(image, ":")
	if colon <= slash || colon == len(image)-1 {
		return fmt.Errorf("InvenTree image %q must include an explicit version tag", image)
	}
	tag := image[colon+1:]
	if tag == "latest" || tag == "stable" {
		return fmt.Errorf("InvenTree image tag %q is floating; use an explicit version tag", tag)
	}
	return nil
}
