//go:build level1 && level2

package level1

import (
	"bytes"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const s3Endpoint = "http://rustfs:9000"

// init makes every test in this package keep encrypted state in S3, in one bucket per project.
func init() {
	if err := os.Setenv("TF_ENCRYPTION", encryption("fake-passphrase-for-tests")); err != nil {
		panic(err)
	}
	createState = createBucket
	copyState = copyBucket
}

var baseStates = []string{
	"infrastructure/app/api/terraform.tfstate",
	"infrastructure/app/web/terraform.tfstate",
	"infrastructure/database/terraform.tfstate",
	"infrastructure/dns/terraform.tfstate",
	"infrastructure/network/terraform.tfstate",
	"infrastructure/secrets/terraform.tfstate",
	"infrastructure/standalone/terraform.tfstate",
}

func TestStoredStateIsEncrypted(t *testing.T) {
	t.Parallel()
	keys, err := listBucket(base)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, baseStates) {
		t.Fatalf("the bucket holds %v, want %v", keys, baseStates)
	}
	for _, key := range keys {
		stored, err := s3("GET", bucket(base)+"/"+key)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(stored, []byte(`"encrypted_data"`)) {
			t.Errorf("%s has no encrypted data", key)
		}
		for _, plain := range []string{`"resources"`, `"outputs"`, marker} {
			if bytes.Contains(stored, []byte(plain)) {
				t.Errorf("%s contains %s in plain text", key, plain)
			}
		}
	}

	// The marker is only missing above because of the encryption: it is there once decrypted.
	pull := exec.Command("terragrunt", "state", "pull")
	pull.Dir = filepath.Join(base, "infrastructure/secrets")
	decrypted, err := pull.Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(decrypted, []byte(marker)) {
		t.Error("the decrypted state of secrets lacks the marker")
	}
}

// The real output values must reach the units that use them. A plan with mock values would also succeed.
func TestDependentsReceiveOutputsFromEncryptedState(t *testing.T) {
	t.Parallel()
	variables := filepath.Join(t.TempDir(), "variables")
	runPlan(t, appliedProject(t), append(tamper(t, `
		for unit in database app/api app/web dns; do
			jq --raw-output --arg unit "$unit" '.variables | to_entries[]
				| select(.key | IN("network_name", "network_cidr", "database_host", "target"))
				| "\($unit) \(.key)=\(.value.value)"' "$json/$unit/tfplan.json"
		done >"$VARIABLES"
	`), "VARIABLES="+variables)...)
	got, err := os.ReadFile(variables)
	if err != nil {
		t.Fatal(err)
	}

	output := func(unit, name string) string {
		t.Helper()
		command := exec.Command("terragrunt", "output", "-raw", name)
		command.Dir = filepath.Join(base, "infrastructure", unit)
		value, err := command.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(value)
	}
	host := output("database", "host")
	want := "database network_cidr=" + output("network", "cidr") + "\n" +
		"database network_name=" + output("network", "name") + "\n" +
		"app/api database_host=" + host + "\n" +
		"app/web database_host=" + host + "\n" +
		"dns target=web.example.invalid\n"
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Units without dependencies can't read their state, so they fail. The rest depend on one of those.
func TestUnusablePassphrase(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, encryption string }{
		{"wrong", encryption("another-fake-passphrase")},
		{"empty", encryption("")},
		{"no encryption settings", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			checkPlan(t, appliedProject(t), 1, `
UNIT        STATUS   CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api     blocked  -       -       -        -        -       -       -     -       no
app/web     blocked  -       -       -        -        -       -       -     -       no
database    blocked  -       -       -        -        -       -       -     -       no
dns         blocked  -       -       -        -        -       -       -     -       no
network     failed   -       -       -        -        -       -       -     -       no
secrets     failed   -       -       -        -        -       -       -     -       no
standalone  failed   -       -       -        -        -       -       -     -       no

Risk: high
`, "TF_ENCRYPTION="+test.encryption)
		})
	}
}

// The storage goes away while database is being applied, so OpenTofu can neither save the state nor release its lock. The
// recovery follows the steps in docs/cli.md.
func TestStorageFailsDuringApply(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	target, err := url.Parse(s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	var down atomic.Bool
	proxy := httputil.NewSingleHostReverseProxy(target)
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(storage.Close)
	edit(t, filepath.Join(project, "backend.hcl"), s3Endpoint, storage.URL)
	applyScenario(t, "slow-apply", project)
	finish := filepath.Join(t.TempDir(), "finish")
	edit(t, filepath.Join(project, "infrastructure/database/main.tf"), "while :;", "while ! [ -e "+finish+" ];")

	run := newRun(t, "apply", project)
	run.cmd.Env = append(run.cmd.Env, "GRUNTLED_RETRY_MAX_ATTEMPTS=3", "GRUNTLED_RETRY_INITIAL_BACKOFF=1s")
	run.start(t)
	waitForFile(t, filepath.Join(project, "infrastructure/database/slow-started"))
	for _, unit := range []string{"network", "secrets", "standalone"} {
		run.waitForApplied(t, unit)
	}
	down.Store(true)
	if err := os.WriteFile(finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = run.cmd.Wait()
	if exit := run.cmd.ProcessState.ExitCode(); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkApplied(t, false)
	run.checkSaved(t, "apply", "incomplete", "failed")
	run.checkStatuses(t, map[string]string{"network": "applied", "database": "failed", "app/api": "blocked", "dns": "blocked"})
	if got := run.attempts(t); len(got) != 1 {
		t.Errorf("got attempts %q, want one", got)
	}
	files := recoveryFiles(t, project)
	if len(files) != 1 {
		t.Fatalf("got recovery files %q, want one", files)
	}
	run.checkError(t, "database", files[0])
	if text := readFile(t, files[0]); !strings.Contains(text, `"encrypted_data"`) || strings.Contains(text, marker) {
		t.Error("the recovery file isn't encrypted")
	}

	// It stays blocked, also when the storage works again.
	checkBlocked(t, project)
	down.Store(false)
	checkBlocked(t, project)
	unblock(t, project, 1)

	database := filepath.Join(project, "infrastructure/database")
	recovered := t.TempDir()
	shell(t, database, `
		cp "$file" "$dir/terraform.tfstate"
		(cd "$dir" && TF_WORKSPACE= tofu state pull >recovered.tfstate)
		terragrunt state pull >"$dir/stored.tfstate"
		serial() { grep -oE '"serial": *[0-9]+' "$1" | grep -oE '[0-9]+'; }
		lineage() { grep -oE '"lineage": *"[^"]*"' "$1"; }
		[ "$(serial "$dir/recovered.tfstate")" -gt "$(serial "$dir/stored.tfstate")" ]
		[ "$(lineage "$dir/recovered.tfstate")" = "$(lineage "$dir/stored.tfstate")" ]
		! TG_NO_COLOR=true terragrunt state push "$dir/recovered.tfstate" 2>"$dir/error"
		id=$(sed -nE 's/^ *ID: +([0-9a-f-]+)$/\1/p' "$dir/error" | head -n 1)
		terragrunt force-unlock -force "$id"
		terragrunt state push "$dir/recovered.tfstate"
	`, "file="+files[0], "dir="+recovered)
	unblock(t, project, 1)
	if err := os.Remove(files[0]); err != nil {
		t.Fatal(err)
	}
	unblock(t, project, 0)

	// The resource that was created during the failure is known, so nothing is created a second time.
	created := regexp.MustCompile(`"name":\s*"slow"`)
	before := pullState(t, project, "database")
	if !created.MatchString(before) || strings.Contains(before, `"tainted"`) {
		t.Errorf("the recovered state lacks the new resource:\n%s", before)
	}
	again := apply(t, project, 0)
	again.checkStatuses(t, map[string]string{"database": "applied  0 +0 +0", "dns": "applied"})
	if after := pullState(t, project, "database"); after != before {
		t.Errorf("the next apply changed the state, before:\n%s\nafter:\n%s", before, after)
	}
}

// waitForLock waits until this apply waits for the state lock that another one holds on database. On a slow machine, OpenTofu also says
// that it is acquiring a lock when nobody else holds it. So this looks only at what it printed for database, and only in this run.
func (r *planRun) waitForLock(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(patience); ; time.Sleep(100 * time.Millisecond) {
		// The log is there from the start of the run to its end.
		logs, _ := filepath.Glob(filepath.Join(r.scratch, "*/log.txt"))
		if len(logs) == 1 {
			if log, err := os.ReadFile(logs[0]); err == nil && strings.Contains(string(log), "[database] tofu: Acquiring state lock") {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the second apply never waited for the lock")
		}
	}
}

// storageForTwo returns the address of an S3 storage for two applies that wait for each other's locks. It refuses what refuse says.
//
// If OpenTofu can't get a lock, it asks who holds it. If that lock was released in between, it gives up, whatever -lock-timeout says. The
// tests would hit that now and then, because the first apply ends soon after the second one starts to wait. So whoever asks too late gets
// an answer all the same, waits, and tries again.
func storageForTwo(t *testing.T, refuse func(*http.Request) bool) string {
	t.Helper()
	target, err := url.Parse(s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	isLock := func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, ".tflock") }
	// What was last written to each lock, or would have been. OpenTofu only needs it to be complete.
	var locks sync.Map
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(response *http.Response) error {
		r := response.Request
		if r.Method != http.MethodGet || !isLock(r) || response.StatusCode != http.StatusNotFound {
			return nil
		}
		lock, found := locks.Load(r.URL.Path)
		if !found {
			return nil
		}
		_ = response.Body.Close()
		text := lock.([]byte)
		response.StatusCode, response.Status = http.StatusOK, "200 OK"
		response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(text)), int64(len(text))
		response.Header = http.Header{"Content-Length": {strconv.Itoa(len(text))}, "Content-Type": {"application/json"}}
		return nil
	}
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse != nil && refuse(r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPut && isLock(r) {
			text, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			locks.Store(r.URL.Path, text)
			r.Body = io.NopCloser(bytes.NewReader(text))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(storage.Close)
	return storage.URL
}

// The first apply can't save the state of database, but it can still release the lock that the second one waits for. The second
// one started when nothing was blocked, and still must not create the resource again.
func TestUnsavedStateWhileAnotherApplyWaits(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	edit(t, filepath.Join(project, "backend.hcl"), s3Endpoint, storageForTwo(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/database/terraform.tfstate")
	}))
	applyScenario(t, "slow-apply", project)
	finish, created := filepath.Join(t.TempDir(), "finish"), filepath.Join(t.TempDir(), "created")
	edit(t, filepath.Join(project, "infrastructure/database/main.tf"), "while :;", "echo x >>"+created+"; while ! [ -e "+finish+" ];")

	first := startSlowApply(t, project)
	second := newRun(t, "apply", project)
	second.start(t)
	second.waitForLock(t)
	if err := os.WriteFile(finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = first.cmd.Wait()
	_ = second.cmd.Wait()
	if len(recoveryFiles(t, project)) != 1 {
		t.Errorf("got recovery files %q, want one", recoveryFiles(t, project))
	}
	if got := readFile(t, created); got != "x\n" {
		t.Errorf("the resource was created %d times", strings.Count(got, "x"))
	}
	for _, run := range []*planRun{first, second} {
		if exit := run.cmd.ProcessState.ExitCode(); exit != 1 {
			t.Errorf("exit code %d, want 1", exit)
		}
		run.checkStatuses(t, map[string]string{"database": "failed"})
	}
	second.checkError(t, "database", "gruntled refused to apply this")
	checkBlocked(t, project)
}

// While one apply changes a unit, another one plans it. If the backend locks the state, that plan is made afterwards. If not, it
// is outdated and must not be applied.
func TestTwoAppliesOfAUnit(t *testing.T) {
	t.Parallel()
	for _, locks := range []bool{true, false} {
		t.Run("locks: "+strconv.FormatBool(locks), func(t *testing.T) {
			t.Parallel()
			project := appliedProject(t)
			edit(t, filepath.Join(project, "backend.hcl"), s3Endpoint, storageForTwo(t, nil))
			if !locks {
				edit(t, filepath.Join(project, "root.hcl"), "use_lockfile                = true", "use_lockfile                = false")
			}
			applyScenario(t, "slow-apply", project)
			finish, created := filepath.Join(t.TempDir(), "finish"), filepath.Join(t.TempDir(), "created")
			edit(t, filepath.Join(project, "infrastructure/database/main.tf"), "while :;", "setsid sleep 86400 </dev/null >/dev/null 2>&1 & echo x >>"+created+"; while ! [ -e "+finish+" ];")
			first := startSlowApply(t, project)
			second := newRun(t, "apply", project)
			second.start(t)
			if locks {
				second.waitForLock(t)
			} else {
				_ = second.cmd.Wait()
				second.checkStatuses(t, map[string]string{"database": "failed"})
				second.checkError(t, "database", "another run is applying the same unit")
			}
			if err := os.WriteFile(finish, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			_ = first.cmd.Wait()
			if exit := first.cmd.ProcessState.ExitCode(); exit != 0 {
				t.Errorf("the first apply exited with %d\n%s", exit, &first.stderr)
			}
			if locks {
				_ = second.cmd.Wait()
				if exit := second.cmd.ProcessState.ExitCode(); exit != 0 {
					t.Errorf("the second apply exited with %d\n%s", exit, &second.stderr)
				}
			} else {
				// This is what a retry does. The process that the first apply left behind must not keep the unit locked.
				apply(t, project, 0)
			}
			if got := readFile(t, created); got != "x\n" {
				t.Errorf("the resource was created %d times", strings.Count(got, "x"))
			}
		})
	}
}

// encryption returns a TF_ENCRYPTION value that encrypts state and saved plans, and refuses unencrypted ones.
func encryption(passphrase string) string {
	return fmt.Sprintf(`
key_provider "pbkdf2" "passphrase" {
  passphrase = %q
  iterations = 200000 # The minimum, because deriving keys takes most of the test's time.
}
method "aes_gcm" "passphrase" {
  keys = key_provider.pbkdf2.passphrase
}
state {
  method   = method.aes_gcm.passphrase
  enforced = true
}
plan {
  method   = method.aes_gcm.passphrase
  enforced = true
}
`, passphrase)
}

// bucket returns the name of a project's bucket.
func bucket(project string) string {
	return fmt.Sprintf("gruntled-test-%.8x", sha256.Sum256([]byte(project)))
}

// createBucket creates a project's bucket and makes the project keep its state there.
func createBucket(project string) error {
	if _, err := s3("PUT", bucket(project)); err != nil {
		return err
	}
	file := filepath.Join(project, "backend.hcl")
	config := fmt.Sprintf("locals {\n  type = \"s3\"\n  s3_endpoint = %q\n  s3_bucket = %q\n}\n", s3Endpoint, bucket(project))
	return os.WriteFile(file, []byte(config), 0o644)
}

func copyBucket(from, to string) error {
	keys, err := listBucket(from)
	if err != nil {
		return err
	}
	for _, key := range keys {
		source := "x-amz-copy-source: /" + bucket(from) + "/" + key
		if _, err := s3("PUT", bucket(to)+"/"+key, "--header", source); err != nil {
			return err
		}
	}
	return nil
}

// listBucket returns the sorted keys of the objects in a project's bucket.
func listBucket(project string) ([]string, error) {
	data, err := s3("GET", bucket(project))
	if err != nil {
		return nil, err
	}
	var list struct {
		Keys []string `xml:"Contents>Key"`
	}
	if err := xml.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	return list.Keys, nil
}

// s3 sends a request and returns the response body. It retries, because RustFS may still be starting.
func s3(method, path string, args ...string) ([]byte, error) {
	args = append(args, "--silent", "--show-error", "--fail", "--retry", "30", "--retry-delay", "1",
		"--retry-all-errors", "--aws-sigv4", "aws:amz:us-east-1:s3",
		"--user", os.Getenv("AWS_ACCESS_KEY_ID")+":"+os.Getenv("AWS_SECRET_ACCESS_KEY"),
		"--request", method, s3Endpoint+"/"+path)
	var stderr bytes.Buffer
	curl := exec.Command("curl", args...)
	curl.Stderr = &stderr
	body, err := curl.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w\n%s", method, path, err, &stderr)
	}
	return body, nil
}
