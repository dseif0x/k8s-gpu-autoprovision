package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"

	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type GPUNode struct {
	Name              string        // Node name in the cluster
	GpuCount          int           // GPUs provided by this ONE node
	ScaleUpEndpoint   string        // Webhook to power the VM on / add to pool
	ScaleDownEndpoint string        // Webhook to power the VM off / remove from pool
	ScaleDownDelay    time.Duration // How long the node must stay idle before power-off
}

// defaultScaleDownDelay is how long a node must stay idle before it is powered
// off, unless overridden by SCALE_DOWN_DELAY (global) or <NAME>_SCALE_DOWN_DELAY
// (per node).
const defaultScaleDownDelay = 5 * time.Minute

// WakeLabel lets a pod that needs no GPU keep a managed node up, e.g. CI
// runner pods whose builds run on the GPU node's CPUs. A pending or running
// pod labeled gpu-autoprovision/wake=<node name> counts as demand for that
// node: the node is woken (scale-up endpoint) and not powered off while such
// a pod exists. The pod itself can run anywhere.
const WakeLabel = "gpu-autoprovision/wake"

// wakeRepeat is how often a node wanted through WakeLabel is woken again
// while it runs no GPU pods (the controller cannot see whether it is up).
const wakeRepeat = 3 * time.Minute

func main() {
	nodes := loadGPUNodes()
	if len(nodes) == 0 {
		panic("❌ No nodes configured")
	}

	cfg, _ := rest.InClusterConfig()
	client, _ := kubernetes.NewForConfig(cfg)

	fmt.Printf("🚀 GPU watcher started with %d managed node(s)\n", len(nodes))

	// A pod watch triggers a pass as soon as a GPU pod is pending, so a node
	// is woken within a fraction of a second instead of on the next tick.
	// The ticker still drives scale-down timing and covers watch outages.
	trigger := make(chan struct{}, 1)
	go watchGpuPods(client, trigger)

	idleSince := make(map[string]time.Time)
	wokenAt := make(map[string]time.Time)
	ticker := time.NewTicker(10 * time.Second)
	for {
		select {
		case <-ticker.C:
		case <-trigger:
			// Let a burst of pod events settle into one pass.
			time.Sleep(250 * time.Millisecond)
			select {
			case <-trigger:
			default:
			}
		}
		handleScaling(client, nodes, idleSince, wokenAt)
	}
}

// watchGpuPods signals trigger whenever a pod that requests GPUs is pending,
// or a pod with WakeLabel appears.
// It re-establishes the watch whenever the API server closes it.
func watchGpuPods(client *kubernetes.Clientset, trigger chan<- struct{}) {
	for {
		w, err := client.CoreV1().Pods("").Watch(context.Background(), metav1.ListOptions{})
		if err != nil {
			fmt.Println("❌ Pod watch failed, retrying:", err)
			time.Sleep(5 * time.Second)
			continue
		}
		for ev := range w.ResultChan() {
			if ev.Type != watch.Added && ev.Type != watch.Modified {
				continue
			}
			pod, ok := ev.Object.(*v1.Pod)
			if !ok {
				continue
			}
			wake := ev.Type == watch.Added && pod.Labels[WakeLabel] != ""
			if !wake && (pod.Status.Phase != v1.PodPending || gpuRequest(pod) == 0) {
				continue
			}
			select {
			case trigger <- struct{}{}:
			default: // a pass is already queued
			}
		}
		w.Stop()
		time.Sleep(time.Second)
	}
}

// gpuRequest returns the number of GPUs a pod's containers request.
func gpuRequest(pod *v1.Pod) int {
	n := 0
	for _, c := range pod.Spec.Containers {
		val, ok := c.Resources.Requests["nvidia.com/gpu"]
		if !ok || val.IsZero() {
			continue
		}
		cnt, _ := val.AsInt64()
		n += int(cnt)
	}
	return n
}

func handleScaling(client *kubernetes.Clientset, nodes []*GPUNode, idleSince, wokenAt map[string]time.Time) {
	requested, nodeUsage, pending, wanted, err := collectGpuInfo(client)
	if err != nil {
		fmt.Println("❌ Error collecting GPU info:", err)
		return
	}

	// Build map of currently active nodes (those with any usage)
	activeNodes := make(map[string]*GPUNode)
	currentCap := 0
	used := 0

	for _, n := range nodes {
		if usage, ok := nodeUsage[n.Name]; ok {
			activeNodes[n.Name] = n
			currentCap += n.GpuCount
			used += usage
		}
	}

	available := currentCap - used
	fmt.Printf("📊 Requested: %d GPUs | Used: %d | Available: %d | Pending: %d\n", requested, used, available, pending)

	// -------------------- WAKE LABEL --------------------
	now := time.Now()
	for _, n := range nodes {
		if wanted[n.Name] == 0 {
			delete(wokenAt, n.Name)
			continue
		}
		delete(idleSince, n.Name) // never idle while wanted
		if nodeUsage[n.Name] > 0 {
			continue // runs GPU pods, so it is up
		}
		if last, ok := wokenAt[n.Name]; !ok || now.Sub(last) >= wakeRepeat {
			fmt.Printf("⏰ %d pod(s) labeled %s=%s: waking %s\n", wanted[n.Name], WakeLabel, n.Name, n.Name)
			wokenAt[n.Name] = now
			safePost(n.ScaleUpEndpoint)
		}
	}

	// -------------------- SCALE UP --------------------
	if pending > available {
		// While pods wait for GPUs no node is idle. Without this reset a
		// timer started before the demand survives it, and a node woken for
		// a pod that is then deleted is powered off at once instead of after
		// scaleDownDelay.
		for name := range idleSince {
			delete(idleSince, name)
		}

		needed := pending - available
		fmt.Printf("🔼 Need %d more GPUs to cover pending pods\n", needed)

		// Find inactive nodes and sort by smallest GpuCount first
		var inactive []*GPUNode
		for _, n := range nodes {
			if _, ok := activeNodes[n.Name]; !ok {
				inactive = append(inactive, n)
			}
		}
		sort.Slice(inactive, func(i, j int) bool {
			return inactive[i].GpuCount < inactive[j].GpuCount
		})

		booted := 0
		for _, n := range inactive {
			safePost(n.ScaleUpEndpoint)
			needed -= n.GpuCount
			booted++
			if needed <= 0 {
				break
			}
		}

		if needed > 0 {
			fmt.Printf("⚠️ Still short %d GPUs even after booting %d node(s)\n", needed, booted)
		}

		return
	}

	// -------------------- SCALE DOWN --------------------
	// Only if there is an idle node (usage == 0) that is actually active

	// Track which nodes are currently idle; clear entries for nodes that are no longer idle
	var bestIdle *GPUNode
	for _, n := range nodes {
		if wanted[n.Name] > 0 {
			continue // kept up by WakeLabel pods (timer reset above)
		}
		if usage, exists := nodeUsage[n.Name]; (exists && usage == 0) || !exists {
			if _, seen := idleSince[n.Name]; !seen {
				idleSince[n.Name] = now
				fmt.Printf("⏳ Node %s is idle, will scale down in %s if still idle\n", n.Name, n.ScaleDownDelay)
			}
			if now.Sub(idleSince[n.Name]) >= n.ScaleDownDelay {
				// Pick largest idle node for maximum power saving
				if bestIdle == nil || n.GpuCount > bestIdle.GpuCount {
					bestIdle = n
				}
			}
		} else {
			delete(idleSince, n.Name)
		}
	}

	if bestIdle != nil {
		fmt.Printf("🔽 Powering off idle node %s (%d GPUs)\n", bestIdle.Name, bestIdle.GpuCount)
		delete(idleSince, bestIdle.Name)
		safePost(bestIdle.ScaleDownEndpoint)
	} else {
		fmt.Println("✅ Capacity matches demand – no action")
	}
}

// collectGpuInfo also returns, per node name, how many pending or running pods
// carry WakeLabel for it (wanted).
func collectGpuInfo(client *kubernetes.Clientset) (requested int, usage map[string]int, pending int, wanted map[string]int, err error) {
	usage = map[string]int{}
	wanted = map[string]int{}
	pods, err := client.CoreV1().Pods("").List(context.TODO(), metav1.ListOptions{})
	if err != nil {
		return 0, nil, 0, nil, err
	}

	for i := range pods.Items {
		pod := &pods.Items[i]
		if node := pod.Labels[WakeLabel]; node != "" && pod.DeletionTimestamp == nil &&
			(pod.Status.Phase == v1.PodPending || pod.Status.Phase == v1.PodRunning) {
			wanted[node]++
		}
		cnt := gpuRequest(pod)
		if cnt == 0 {
			continue
		}
		requested += cnt

		if pod.Status.Phase == v1.PodPending {
			pending += cnt
		} else if pod.Status.Phase == v1.PodRunning {
			usage[pod.Spec.NodeName] += cnt
		}
	}
	return requested, usage, pending, wanted, nil
}

func safePost(url string) {
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(url, "application/json", strings.NewReader(`{}`))
	if err != nil {
		fmt.Println("❌ POST to", url, "failed:", err)
		return
	}
	defer resp.Body.Close()
	fmt.Printf("✅ POST to %s [%d]\n", url, resp.StatusCode)
}

// parseDelay reads a Go duration string (e.g. "2m", "120s"), falling back to
// def when it is empty or invalid.
func parseDelay(s string, def time.Duration) time.Duration {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		fmt.Printf("⚠️ Invalid scale-down delay %q, using %s: %v\n", s, def, err)
		return def
	}
	return d
}

func loadGPUNodes() []*GPUNode {
	var nodes []*GPUNode
	// A global default, overridable per node by <NAME>_SCALE_DOWN_DELAY.
	globalDelay := parseDelay(os.Getenv("SCALE_DOWN_DELAY"), defaultScaleDownDelay)
	for _, raw := range os.Environ() {
		parts := strings.SplitN(raw, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key, _ := parts[0], parts[1]

		if !strings.HasSuffix(key, "_GPU_COUNT") {
			continue
		}

		prefix := strings.TrimSuffix(key, "_GPU_COUNT")

		name := os.Getenv(prefix + "_NAME")
		countStr := os.Getenv(prefix + "_GPU_COUNT")
		up := os.Getenv(prefix + "_SCALE_UP_ENDPOINT")
		down := os.Getenv(prefix + "_SCALE_DOWN_ENDPOINT")

		if countStr == "" || up == "" || down == "" || name == "" {
			fmt.Printf("⚠️ Incomplete config for %s\n", prefix)
			continue
		}

		count, err := strconv.Atoi(countStr)
		if err != nil {
			fmt.Printf("⚠️ Invalid GPU_COUNT for %s: %v\n", prefix, err)
			continue
		}

		nodes = append(nodes, &GPUNode{
			Name:              name,
			GpuCount:          count,
			ScaleUpEndpoint:   up,
			ScaleDownEndpoint: down,
			ScaleDownDelay:    parseDelay(os.Getenv(prefix+"_SCALE_DOWN_DELAY"), globalDelay),
		})
	}
	return nodes
}
