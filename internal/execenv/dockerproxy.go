package execenv

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The job's Docker socket (SPEC §6.8). A container job sees its workspace
// at the origin's path, but the Docker daemon resolves bind mounts in its
// own file system, where that path does not exist (the slot lives in a
// volume, or elsewhere on the host): `docker run -v "$PWD":/src` would get
// an empty directory. kran-init therefore starts this proxy as the job's
// user on the job's /var/run/docker.sock. It forwards every request
// unchanged, except that the sources of bind mounts (and of local volumes
// bound to a directory) under the job's own mounts — the workspace, its
// home, the caches — are rewritten to where those directories live on the
// Docker host. A job reaches nothing it could not already bind: the
// targets are its own mounts, and the socket is Docker's anyway.

// dockerMap maps a path in the job container to the same directory on the
// Docker host.
type dockerMap struct {
	Ctr  string `json:"ctr"`
	Host string `json:"host"`
}

// encodeDockerMaps renders maps for KRAN_INIT_DOCKER_MAP.
func encodeDockerMaps(maps []dockerMap) string {
	b, _ := json.Marshal(maps)
	return string(b)
}

// parseDockerMaps reads KRAN_INIT_DOCKER_MAP; entries that are not clean
// absolute paths (or map "/") are dropped. Longest container path first,
// so the workspace wins over the home directory that holds it.
func parseDockerMaps(s string) []dockerMap {
	var in []dockerMap
	if s == "" || json.Unmarshal([]byte(s), &in) != nil {
		return nil
	}
	var out []dockerMap
	for _, m := range in {
		if !cleanAbs(m.Ctr) || !cleanAbs(m.Host) || m.Ctr == "/" {
			continue
		}
		out = append(out, m)
	}
	return sortDockerMaps(out)
}

// sortDockerMaps puts the longest container path first.
func sortDockerMaps(maps []dockerMap) []dockerMap {
	sort.SliceStable(maps, func(i, j int) bool { return len(maps[i].Ctr) > len(maps[j].Ctr) })
	return maps
}

// containerMountSource asks Docker (at sock) where the volume mounted at
// dst in container name lives on the Docker host ("" when unknown).
func containerMountSource(sock, name, dst string) string {
	cl := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}}
	resp, err := cl.Get("http://docker/containers/" + url.PathEscape(name) + "/json")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var c struct {
		Mounts []struct{ Type, Source, Destination string }
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&c) != nil {
		return ""
	}
	for _, m := range c.Mounts {
		if m.Destination == dst && m.Type == "volume" && cleanAbs(m.Source) && m.Source != "/" {
			return m.Source
		}
	}
	return ""
}

// errTmpfsBind: a nested container asked to bind a path under the job's own
// tmpfs. Docker runs on the Docker host, where /kran/tmp is not the job's
// tmpfs but an empty directory of the host: the bind would silently show
// the wrong data, so the proxy refuses it.
var errTmpfsBind = errors.New("it binds a path under " + ctrTmpfs + ", the job's own tmpfs, which the Docker host cannot see (a bind there would be an empty directory of the host's); put what the container needs in the workspace or /tmp, or leave TMPDIR unset")

// underTmpfs reports whether src (a bind source) is the job's tmpfs or in it.
func underTmpfs(src string) bool {
	if !path.IsAbs(src) {
		return false
	}
	p := path.Clean(src)
	return p == ctrTmpfs || strings.HasPrefix(p, ctrTmpfs+"/")
}

func cleanAbs(p string) bool { return p != "" && path.IsAbs(p) && path.Clean(p) == p }

// mapHostPath translates a bind source; ok is false when no map applies.
func mapHostPath(maps []dockerMap, src string) (string, bool) {
	if !path.IsAbs(src) {
		return src, false // a named volume, or a path Docker rejects anyway
	}
	p := path.Clean(src)
	for _, m := range maps {
		if p == m.Ctr {
			return m.Host, true
		}
		if rest, ok := strings.CutPrefix(p, m.Ctr+"/"); ok {
			return m.Host + "/" + rest, true
		}
	}
	return src, false
}

// rewriteBind translates the source of a `-v src:dst[:opts]` bind.
func rewriteBind(maps []dockerMap, bind string) string {
	src, rest, ok := strings.Cut(bind, ":")
	if !ok {
		return bind // an anonymous volume: just a container path
	}
	if h, ok := mapHostPath(maps, src); ok {
		return h + ":" + rest
	}
	return bind
}

var (
	createContainerRe = regexp.MustCompile(`^(/v[0-9.]+)?/containers/create$`)
	createVolumeRe    = regexp.MustCompile(`^(/v[0-9.]+)?/volumes/create$`)
)

// maxRewriteBody bounds the request bodies the proxy parses.
const maxRewriteBody = 16 << 20

// rewriteCreateContainer rewrites HostConfig.Binds and bind Mounts, and
// puts a container the job creates at the job's own place in the kernel's
// kill order (score > 0, applyOOMScore).
//
// With a score, what reaches Docker is always the body kran read and
// encoded again, never the job's bytes, and a body that could mean
// something else to Docker than to kran is refused (an error here is a 400
// from the proxy): one that is not exactly one JSON object (null, an
// array, a string, trailing data), a HostConfig that is not an object, and
// any spelling of HostConfig, OomScoreAdj or OomKillDisable other than
// Docker's own, or one of them given twice. Docker's decoder matches names
// regardless of case (Go's folding: "oomscoreadj", "OomſcoreAdj") and lets
// a later name or a repeated object win; refusing every other spelling,
// rather than renaming it, leaves nothing that depends on two decoders
// folding alike. Values kran does not rewrite stay raw JSON, so large
// integers and null are passed on as written.
func rewriteCreateContainer(maps []dockerMap, score int, body []byte) ([]byte, bool, error) {
	return rewriteCreate(maps, score, "", body)
}

// createdByLabel names, on a container a job creates through kran's Docker
// proxy, the job that created it: the node lists it with the containers it
// counts that are not kran's (proto.OtherContainer.CreatedBy), so a
// machine's owner sees which job left a server running. kran removes
// nothing by it by itself: such a server is often meant to outlive its job;
// `kran trim --left-containers` removes, when asked, those left behind
// (lefttrim.go).
const createdByLabel = "kran.created_by"

// foregroundLabel was the mark of a foreground container at its create;
// the create cannot tell (`compose up -d` and `docker create` ask to attach
// too, review of 15dcf46 F-1), so a job's foreground containers are the
// ones its proxy passed an attach stream to (attachRecord). The proxy owns
// the key: a job's own kran.foreground is dropped at create (F-5).
const foregroundLabel = "kran.foreground"

// attachRe is an attach call: POST /containers/{ref}/attach (docker run,
// start -a, attach, compose up without -d, compose run) and its websocket
// form.
var attachRe = regexp.MustCompile(`^(/v[0-9.]+)?/containers/([^/]+)/attach(/ws)?$`)

// attachedRef is the container a request attaches a stream to ("" for
// none): stream=1 and stdin, stdout or stderr. `docker logs -f` is not an
// attach.
func attachedRef(req *http.Request) string {
	m := attachRe.FindStringSubmatch(req.URL.Path)
	if m == nil {
		return ""
	}
	q := req.URL.Query()
	on := func(k string) bool { v := q.Get(k); return v == "1" || strings.EqualFold(v, "true") }
	if !on("stream") || !(on("stdin") || on("stdout") || on("stderr")) {
		return ""
	}
	return m[2]
}

// attachRecord appends the job's attaches to a file, one line each:
// "attach <ref>" when the proxy passes an attach stream on, "detach <ref>"
// when that connection ends (jobctrend.go reads it).
type attachRecord struct {
	mu     sync.Mutex
	path   string
	onNote func() // tests: after each line
}

func (r *attachRecord) note(ev, ref string) {
	if r == nil || r.path == "" || ref == "" || strings.ContainsAny(ref, " \n") {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := os.OpenFile(r.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	f.WriteString(ev + " " + ref + "\n")
	f.Close()
	if r.onNote != nil {
		r.onNote()
	}
}

// rewriteCreate is rewriteCreateContainer for job (its ID, "" for none):
// the container is also labelled createdByLabel=job.
func rewriteCreate(maps []dockerMap, score int, job string, body []byte) ([]byte, bool, error) {
	return rewriteCreateSet(maps, score, job, "", "", body)
}

// rewriteCreateSet is rewriteCreate with the job's CPU pool (cpuset, "" for
// none, SPEC §6.8): a container the job creates (and that does not outlive
// it) runs on the pool's CPUs too, so on a node with a cpuset (cpu_pool, a
// reserve) the job and its siblings together keep at most that many CPUs
// busy, as a default against accidents, not a fence (the job may still
// `docker update` them, or reach Docker's socket itself). A create that names
// CPUs of its own keeps those of them in the pool (the narrower); one whose
// CPUs lie all outside the pool gets the pool. It bounds WHICH CPUs a
// sibling runs on, nothing else: no ceiling (cpu.max) and no memory cap.
//
// parent (the pool's parent cgroup on a Mac, poolparent.go; "" for none)
// puts every container the job creates under it, kept ones too, whatever
// the create asks; other spellings of CgroupParent are refused.
func rewriteCreateSet(maps []dockerMap, score int, job, cpuset, parent string, body []byte) ([]byte, bool, error) {
	// With a score or a job to label, the body must read to Docker as it
	// reads to kran (checkCreateKeys): Labels, like the score's keys, only
	// in Docker's own spelling and once, so kran.created_by is not lost to
	// a "labels" Docker would take instead (review, OOM round 2, F4).
	if score > 0 || job != "" || cpuset != "" || parent != "" {
		if err := checkCreateKeys(body, cpuset != "", parent != ""); err != nil {
			return nil, false, err
		}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, false, err
	}
	if top == nil {
		if score > 0 || cpuset != "" || parent != "" {
			return nil, false, errors.New("the request body is not a JSON object")
		}
		return body, false, nil
	}
	labelled := false
	if job != "" {
		var labels map[string]string
		if raw, ok := top["Labels"]; ok {
			json.Unmarshal(raw, &labels)
		}
		if labels == nil {
			labels = map[string]string{}
		}
		labels[createdByLabel] = job
		delete(labels, foregroundLabel) // kran's key, not the job's (F-5)
		top["Labels"], _ = json.Marshal(labels)
		labelled = true
	}
	var hc map[string]json.RawMessage
	if raw, ok := top["HostConfig"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &hc); err != nil {
			if score > 0 || cpuset != "" || parent != "" {
				return nil, false, errors.New("HostConfig is not a JSON object")
			}
			return body, false, nil
		}
	}
	if hc == nil {
		if score <= 0 && cpuset == "" && parent == "" {
			if labelled {
				out, err := json.Marshal(top)
				return out, err == nil, err
			}
			return body, false, nil
		}
		hc = map[string]json.RawMessage{}
	}
	var changed bool
	if outlivesJob(hc) {
		changed = applyOOMFloor(hc)
	} else {
		changed = applyOOMScore(hc, score)
	}
	// A container that outlives the job (a builder, a database served to
	// later jobs) is not pinned: Docker checks its cpuset at every start,
	// and the pool's highest CPU ids are the first a shrunk VM loses, so it
	// could no longer start. It is counted as today and bounded with the
	// node's kept containers in the parent-cgroup phase.
	if cpuset != "" && !outlivesJob(hc) && applyCPUSet(hc, cpuset) {
		changed = true
	}
	if parent != "" {
		var asked string
		json.Unmarshal(hc["CgroupParent"], &asked)
		if asked != parent {
			hc["CgroupParent"], _ = json.Marshal(parent)
			changed = true
		}
	}
	if raw, ok := hc["Binds"]; ok {
		var binds []string
		if json.Unmarshal(raw, &binds) == nil {
			for i, b := range binds {
				if src, _, _ := strings.Cut(b, ":"); underTmpfs(src) {
					return nil, false, errTmpfsBind
				}
				if nb := rewriteBind(maps, b); nb != b {
					binds[i], changed = nb, true
				}
			}
			hc["Binds"], _ = json.Marshal(binds)
		}
	}
	if raw, ok := hc["Mounts"]; ok {
		var mounts []map[string]json.RawMessage
		if json.Unmarshal(raw, &mounts) == nil {
			for _, mt := range mounts {
				var typ, src string
				json.Unmarshal(mt["Type"], &typ)
				if typ != "bind" || json.Unmarshal(mt["Source"], &src) != nil {
					continue
				}
				if underTmpfs(src) {
					return nil, false, errTmpfsBind
				}
				if h, ok := mapHostPath(maps, src); ok {
					mt["Source"], _ = json.Marshal(h)
					changed = true
				}
			}
			hc["Mounts"], _ = json.Marshal(mounts)
		}
	}
	if !changed && score <= 0 && !labelled && cpuset == "" && parent == "" {
		return body, false, nil
	}
	top["HostConfig"], _ = json.Marshal(hc)
	out, err := json.Marshal(top)
	return out, err == nil, err
}

// checkCreateKeys refuses a create body whose meaning to Docker could
// differ from kran's reading (see rewriteCreateContainer): exactly one
// JSON object, HostConfig and Labels in Docker's spelling at most once,
// and in HostConfig OomScoreAdj, OomKillDisable and RestartPolicy (and,
// with the job's CPU pool to apply, CpusetCpus) in Docker's spelling at
// most once.
func checkCreateKeys(body []byte, cpuset, parent bool) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return errors.New("the request body is not a JSON object")
	}
	top, err := scanKeys(dec, "HostConfig", "Labels")
	if err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("the request body has more after its JSON object")
	}
	if hc := bytes.TrimSpace(top["HostConfig"]); len(hc) > 0 && hc[0] == '{' {
		sub := json.NewDecoder(bytes.NewReader(hc))
		sub.Token()
		names := []string{"OomScoreAdj", "OomKillDisable", "RestartPolicy"}
		if cpuset {
			names = append(names, "CpusetCpus")
		}
		if parent {
			names = append(names, "CgroupParent")
		}
		if _, err := scanKeys(sub, names...); err != nil {
			return err
		}
	}
	return nil
}

// scanKeys reads the rest of an object whose '{' dec has read and returns
// the values of names. A key that Docker would read as one of names
// (strings.EqualFold, as Go's decoder folds) must be spelled as that name
// and appear once.
func scanKeys(dec *json.Decoder, names ...string) (map[string]json.RawMessage, error) {
	found := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := t.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		for _, n := range names {
			if !strings.EqualFold(key, n) {
				continue
			}
			if key != n {
				return nil, fmt.Errorf("%q is not Docker's spelling of %s; write %s", key, n, n)
			}
			if _, dup := found[n]; dup {
				return nil, fmt.Errorf("%s is given more than once", n)
			}
			found[n] = val
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return found, nil
}

// applyOOMScore gives a container a job creates through the proxy (a test
// database, a compose service) at least the job's own oom_score_adj
// (ctrOOMScoreDefault, ctrOOMScoreExplicit): in a full VM or host the
// kernel then takes what kran's jobs started before the machine's own
// containers, which sit at 0. A higher score asked for is kept; a lower or
// negative one is raised to the job's, and OomKillDisable is dropped, so a
// container a job creates through the proxy does not rank below the
// machine's own containers. This is a default against accidents, not a
// fence: the job can reach Docker's own socket, a privileged exec can
// re-score a container, and build steps run at dockerd's score (SPEC
// §6.8). score <= 0 (rootless Docker for a job that is no borrower, or an
// image of an older kran): nothing changes.
func applyOOMScore(hc map[string]json.RawMessage, score int) bool {
	if score <= 0 {
		return false
	}
	changed := false
	asked := 0
	if raw, ok := hc["OomScoreAdj"]; ok {
		json.Unmarshal(raw, &asked)
	}
	if asked < score {
		hc["OomScoreAdj"], _ = json.Marshal(score)
		changed = true
	}
	var disable bool
	if raw, ok := hc["OomKillDisable"]; ok && json.Unmarshal(raw, &disable) == nil && disable {
		hc["OomKillDisable"], _ = json.Marshal(false)
		changed = true
	}
	return changed
}

// applyCPUSet sets HostConfig.CpusetCpus to the job's pool, or keeps the
// CPUs the create names where they lie in the pool (the narrower of the
// two); a create naming only CPUs outside the pool, or a list kran cannot
// read, gets the pool.
func applyCPUSet(hc map[string]json.RawMessage, pool string) bool {
	want := pool
	var asked string
	if raw, ok := hc["CpusetCpus"]; ok && json.Unmarshal(raw, &asked) == nil && strings.TrimSpace(asked) != "" {
		if a, p := parseCPUList(asked), parseCPUList(pool); a != nil && p != nil {
			in := map[int]bool{}
			for _, c := range p {
				in[c] = true
			}
			var both []int
			for _, c := range a {
				if in[c] {
					both = append(both, c)
				}
			}
			if len(both) > 0 {
				sort.Ints(both)
				want = cpuList(both)
			}
		}
	}
	if asked == want {
		return false
	}
	hc["CpusetCpus"], _ = json.Marshal(want)
	return true
}

// outlivesJob reports whether a container created with this HostConfig
// outlives the job that creates it, as the proxy can see it at create time:
// a restart policy of "always" or "unless-stopped" (Docker starts it again
// after it ends, after the engine's restart and the VM's: a test database
// server, a compose service meant to stay). The proxy cannot see whether a
// job will remove a container it created; one without such a policy is the
// job's, ends with it or is left behind, and keeps the job's score.
func outlivesJob(hc map[string]json.RawMessage) bool {
	var rp struct{ Name string }
	if raw, ok := hc["RestartPolicy"]; !ok || json.Unmarshal(raw, &rp) != nil {
		return false
	}
	return rp.Name == "always" || rp.Name == "unless-stopped"
}

// applyOOMFloor gives a container that outlives its job (outlivesJob)
// Docker's 0, the machine's own containers' place in the kill order, never
// the job's score: it serves every later job, and a job's memory must not
// end it before the jobs (SPEC §6.8). A higher score asked for is kept; a
// negative one is raised to 0, and OomKillDisable is dropped.
func applyOOMFloor(hc map[string]json.RawMessage) bool {
	changed := false
	if raw, ok := hc["OomScoreAdj"]; ok {
		asked := 0
		if json.Unmarshal(raw, &asked) != nil || asked < 0 {
			hc["OomScoreAdj"], _ = json.Marshal(0)
			changed = true
		}
	}
	var disable bool
	if raw, ok := hc["OomKillDisable"]; ok && json.Unmarshal(raw, &disable) == nil && disable {
		hc["OomKillDisable"], _ = json.Marshal(false)
		changed = true
	}
	return changed
}

// proxyCPUSet reads the job's CPU pool for rewriteCreateSet from
// KRAN_INIT_CPUSET (set by kran next to its own --cpuset-cpus); anything
// that is not a CPU list means none.
func proxyCPUSet(v string) string {
	ids := parseCPUList(v)
	if len(ids) == 0 {
		return ""
	}
	sort.Ints(ids)
	return cpuList(ids)
}

// proxyParent reads the pool's parent cgroup from KRAN_INIT_CGROUP_PARENT
// (set by kran next to its own --cgroup-parent); anything but one level
// below the root means none.
func proxyParent(v string) string {
	if !poolParentNameRe.MatchString(v) {
		return ""
	}
	return v
}

// proxyOOMScore reads the job's score for applyOOMScore from
// KRAN_INIT_OOM_SCORE (set by kran only next to its own --oom-score-adj);
// anything but 1..1000 means none.
func proxyOOMScore(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 1000 {
		return 0
	}
	return n
}

// rewriteCreateVolume rewrites the device of a local volume bound to a
// directory (compose: driver_opts {type: none, o: bind, device: ./data}).
func rewriteCreateVolume(maps []dockerMap, body []byte) ([]byte, bool, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, false, err
	}
	var opts map[string]string
	if raw, ok := top["DriverOpts"]; !ok || json.Unmarshal(raw, &opts) != nil {
		return body, false, nil
	}
	isBind := false
	for _, o := range strings.Split(opts["o"], ",") {
		isBind = isBind || o == "bind" || o == "rbind"
	}
	if isBind && underTmpfs(opts["device"]) {
		return nil, false, errTmpfsBind
	}
	h, ok := mapHostPath(maps, opts["device"])
	if !isBind || !ok {
		return body, false, nil
	}
	opts["device"] = h
	top["DriverOpts"], _ = json.Marshal(opts)
	out, err := json.Marshal(top)
	return out, err == nil, err
}

// rewriteRequest replaces the body of a create request whose mounts need
// mapping, or (with a score) of every container create. A container
// create it cannot read is refused when the job has a score; anything else
// it cannot parse goes to Docker unchanged (and Docker reports the error,
// as without kran).
func rewriteRequest(maps []dockerMap, score int, job string, req *http.Request) error {
	return rewriteRequestSet(maps, score, job, "", "", req)
}

// rewriteRequestSet is rewriteRequest with the job's CPU pool (cpuset) and
// the pool's parent cgroup (parent).
func rewriteRequestSet(maps []dockerMap, score int, job, cpuset, parent string, req *http.Request) error {
	if req.Method != http.MethodPost || (len(maps) == 0 && score <= 0 && job == "" && cpuset == "" && parent == "") {
		return nil
	}
	var fn func([]dockerMap, []byte) ([]byte, bool, error)
	switch p := req.URL.Path; {
	case createContainerRe.MatchString(p):
		fn = func(m []dockerMap, b []byte) ([]byte, bool, error) {
			return rewriteCreateSet(m, score, job, cpuset, parent, b)
		}
	case createVolumeRe.MatchString(p):
		fn = rewriteCreateVolume
	default:
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxRewriteBody+1))
	req.Body.Close()
	if err != nil {
		return err
	}
	if len(body) > maxRewriteBody {
		return errors.New("request body too large")
	}
	nb, changed, err := fn(maps, body)
	if errors.Is(err, errTmpfsBind) {
		return fmt.Errorf("the Docker proxy refused this request: %w", err)
	}
	if err != nil && (score > 0 || job != "" || cpuset != "" || parent != "") && createContainerRe.MatchString(req.URL.Path) {
		// Passed on unread it could reach Docker with any score it asks.
		return fmt.Errorf("the Docker proxy refused this container create (%v); kran gives the containers a job creates the job's place in the kernel's kill order and passes on only a create it can read", err)
	}
	if err == nil && changed {
		body = nb
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.TransferEncoding = nil
	req.Header.Del("Content-Length")
	return nil
}

// DockerProxy implements `kran internal docker-proxy --listen <sock>
// --upstream <sock>` (maps in KRAN_INIT_DOCKER_MAP). It runs until killed:
// the job's container ends it.
func DockerProxy(args []string) int {
	fs := flag.NewFlagSet("docker-proxy", flag.ContinueOnError)
	listen := fs.String("listen", "", "socket to serve")
	upstream := fs.String("upstream", "", "Docker's socket")
	record := fs.String("record", "", "file the job's attaches are appended to")
	if err := fs.Parse(args); err != nil || *listen == "" || *upstream == "" {
		fmt.Fprintln(os.Stderr, "usage: kran internal docker-proxy --listen <socket> --upstream <socket>")
		return 2
	}
	maps := parseDockerMaps(os.Getenv("KRAN_INIT_DOCKER_MAP"))
	score := proxyOOMScore(os.Getenv("KRAN_INIT_OOM_SCORE"))
	// The job's /tmp is a volume of its own container, created with it:
	// only Docker knows where it lives.
	if name := os.Getenv("KRAN_INIT_CONTAINER"); name != "" {
		if dir := containerMountSource(*upstream, name, ctrTmp); dir != "" {
			maps = sortDockerMaps(append(maps, dockerMap{Ctr: ctrTmp, Host: dir}))
		}
		// So is a fresh home of its own (SPEC §6.8).
		if home := os.Getenv("HOME"); os.Getenv("KRAN_INIT_HOME_FRESH") != "" && path.IsAbs(home) {
			if dir := containerMountSource(*upstream, name, path.Clean(home)); dir != "" {
				maps = sortDockerMaps(append(maps, dockerMap{Ctr: path.Clean(home), Host: dir}))
			}
		}
	}
	os.Remove(*listen)
	ln, err := net.Listen("unix", *listen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "kran: docker proxy: %v\n", err)
		return 1
	}
	os.Chmod(*listen, 0o660)
	serveDockerProxyRec(ln, *upstream, maps, score, os.Getenv("KRAN_JOB_ID"), proxyCPUSet(os.Getenv("KRAN_INIT_CPUSET")), proxyParent(os.Getenv("KRAN_INIT_CGROUP_PARENT")), &attachRecord{path: *record})
	return 1
}

// serveDockerProxy accepts until ln fails.
func serveDockerProxy(ln net.Listener, upstream string, maps []dockerMap, score int) {
	serveDockerProxyFor(ln, upstream, maps, score, "")
}

// serveDockerProxyFor is serveDockerProxy for job (its ID): what it creates
// is labelled kran.created_by=job (createdByLabel).
func serveDockerProxyFor(ln net.Listener, upstream string, maps []dockerMap, score int, job string) {
	serveDockerProxyWith(ln, upstream, maps, score, job, "", "")
}

// serveDockerProxyWith is serveDockerProxyFor with the job's CPU pool: what
// it creates runs on the pool's CPUs too (rewriteCreateSet).
func serveDockerProxyWith(ln net.Listener, upstream string, maps []dockerMap, score int, job, cpuset, parent string) {
	serveDockerProxyRec(ln, upstream, maps, score, job, cpuset, parent, nil)
}

// serveDockerProxyRec is serveDockerProxyWith with the job's attach record.
func serveDockerProxyRec(ln net.Listener, upstream string, maps []dockerMap, score int, job, cpuset, parent string, rec *attachRecord) {
	for {
		c, err := ln.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return
		}
		go proxyDockerConnRec(c, upstream, maps, score, job, cpuset, parent, rec)
	}
}

// proxyDockerConn serves one client connection: the first request is
// parsed (and rewritten when it creates a container or volume), the rest
// of the connection is copied raw. A request that does not upgrade the
// connection is sent with "Connection: close", so a client that has more
// to ask opens a new connection, whose first request is parsed again.
// Upgraded connections (attach, exec) carry no further requests.
func proxyDockerConn(c net.Conn, upstream string, maps []dockerMap, score int, job, cpuset, parent string) {
	proxyDockerConnWith(c, upstream, maps, score, job, cpuset, parent, nil, nil)
}

// proxyDockerConnRec is proxyDockerConn that notes an attach stream it
// passes on in rec, and its end.
func proxyDockerConnRec(c net.Conn, upstream string, maps []dockerMap, score int, job, cpuset, parent string, rec *attachRecord) {
	proxyDockerConnWith(c, upstream, maps, score, job, cpuset, parent, rec, nil)
}

// serveDockerProxyNative serves a native job's own Docker socket: what the
// job creates is labelled with it and its attaches go into rec (the job
// dir's record), so its foreground containers end with it (jobctrend.go).
// It never refuses what the engine would take: a create it cannot read or
// label goes on as the job sent it, and unmarked is told (SPEC §6.8).
func serveDockerProxyNative(ln net.Listener, upstream, job string, rec *attachRecord, unmarked func(error)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return
		}
		go proxyDockerConnWith(c, upstream, nil, 0, job, "", "", rec, unmarked)
	}
}

// proxyDockerConnWith is proxyDockerConnRec; with unmarked (a native job's
// proxy) a request kran cannot rewrite is passed on as it came, never
// refused.
func proxyDockerConnWith(c net.Conn, upstream string, maps []dockerMap, score int, job, cpuset, parent string, rec *attachRecord, unmarked func(error)) {
	defer c.Close()
	// A request kran cannot handle must not end the job's proxy (and with
	// it the job's Docker): it ends this connection only.
	defer func() { recover() }()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	up, err := net.Dial("unix", upstream)
	if err != nil {
		proxyError(c, http.StatusBadGateway, "kran: cannot reach Docker: "+err.Error())
		return
	}
	defer up.Close()
	var orig []byte
	var origBody io.ReadCloser
	if unmarked != nil && req.Method == http.MethodPost && req.Body != nil && (createContainerRe.MatchString(req.URL.Path) || createVolumeRe.MatchString(req.URL.Path)) {
		// Kept to be passed on unchanged should the rewrite fail.
		origBody = req.Body
		orig, _ = io.ReadAll(io.LimitReader(origBody, maxRewriteBody+1))
		req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(orig), origBody))
	}
	contentLength := req.ContentLength
	if err := rewriteRequestSet(maps, score, job, cpuset, parent, req); err != nil {
		if unmarked == nil {
			proxyError(c, http.StatusBadRequest, "kran: "+err.Error())
			return
		}
		unmarked(err)
		if origBody != nil {
			req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(orig), origBody))
			req.ContentLength = contentLength
		}
	}
	// One request per connection, also with an Upgrade header: where
	// Docker upgrades it hijacks the connection and the stream belongs to
	// the upgraded protocol; anywhere else Docker answers and closes, so a
	// second request on the connection never reaches Docker unread.
	req.Close = true
	if ref := attachedRef(req); ref != "" && rec != nil {
		rec.note("attach", ref)
		defer rec.note("detach", ref)
	}
	if err := req.Write(up); err != nil {
		// The engine may have answered before it read the whole body (an
		// error: a wrong API version, an authz plugin's denial, an unknown
		// route) and closed: that answer is in the socket, and the client
		// gets it instead of an EOF (review of 1c278f1, R2-2).
		passEarlyAnswer(c, up, req)
		return
	}
	if rewritesResponse(maps, req) {
		// An answer that shows bind sources: map them back.
		resp, err := http.ReadResponse(bufio.NewReader(up), req)
		if err != nil {
			return
		}
		rewriteResponse(maps, resp)
		resp.Close = true
		resp.Write(c)
		resp.Body.Close()
		return
	}
	go func() {
		// Whatever the client sends after the request (stdin of an
		// attached container) goes through as is.
		io.Copy(up, br)
		if cw, ok := up.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
	}()
	io.Copy(c, up)
}

// earlyAnswerWait bounds the read of an answer the engine sent before the
// proxy's write of the request failed.
const earlyAnswerWait = 2 * time.Second

// passEarlyAnswer passes on an answer the engine sent before the request was
// written whole; nothing when there is none.
func passEarlyAnswer(c, up net.Conn, req *http.Request) {
	up.SetReadDeadline(time.Now().Add(earlyAnswerWait))
	resp, err := http.ReadResponse(bufio.NewReader(up), req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	resp.Close = true
	resp.Write(c)
}

func proxyError(c net.Conn, code int, msg string) {
	body, _ := json.Marshal(map[string]string{"message": msg})
	fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %s\r\nConnection: close\r\n\r\n%s",
		code, http.StatusText(code), strconv.Itoa(len(body)), body)
}
