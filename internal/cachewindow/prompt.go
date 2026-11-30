package cachewindow

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
)

// ProbeFollowUpPrompt is the minimal turn sent after sleeping to test whether
// the warmed probe prefix was served from prompt cache.
const ProbeFollowUpPrompt = "Confirm with exactly: OK. Do not call any tools."

const (
	probeInstruction = "Do not call any tools. Reply with exactly: OK"
	probeRecordCount = 73
)

var (
	probeServices = []string{
		"gateway", "scheduler", "indexer", "coordinator", "dispatcher", "collector",
		"validator", "aggregator", "replicator", "router", "broker", "catalog",
		"registry", "telemetry", "checkpoint", "snapshot", "compactor", "resolver",
		"planner", "executor", "ledger", "auditor", "balancer", "watcher",
	}
	probeRegions = []string{
		"us-west-2", "us-east-1", "eu-central-1", "eu-west-1",
		"ap-northeast-1", "ap-southeast-1", "ca-central-1", "sa-east-1",
	}
	probeStates = []string{
		"verified", "synced", "staged", "archived", "mirrored", "drained",
		"primed", "sealed", "quiesced", "rebalanced", "indexed", "committed",
	}
	probeTopics = []string{
		"prefix-boundary", "shard-epoch", "lease-renewal", "journal-segment",
		"wal-horizon", "merkle-root", "bloom-filter", "ring-topology",
		"quota-bucket", "manifest-digest", "frame-sequence", "slot-allocation",
		"cursor-offset", "replica-quorum", "batch-watermark", "cache-partition",
	}
)

// BuildProbePrompt generates a deterministic, incompressible-looking ~4,500-token
// structured reference document prefixed with nonce so concurrent probes never
// share prompt-cache entries, ending with a strict no-tool instruction.
func BuildProbePrompt(nonce string) string {
	if strings.TrimSpace(nonce) == "" {
		nonce = "default-nonce"
	}

	var b strings.Builder
	b.Grow(19500)

	fmt.Fprintf(&b, "Prompt Cache Calibration Reference\n")
	fmt.Fprintf(&b, "Nonce: %s\n", nonce)
	fmt.Fprintf(&b, "Instruction: %s\n\n", probeInstruction)
	fmt.Fprintf(&b, "Reference Manifest (read-only calibration payload):\n")

	for i := 0; i < probeRecordCount; i++ {
		h1 := deriveBlock(nonce, i, 0)
		h2 := deriveBlock(nonce, i, 1)

		svc := probeServices[int(h1[0])%len(probeServices)]
		region := probeRegions[int(h1[1])%len(probeRegions)]
		state := probeStates[int(h1[2])%len(probeStates)]
		topic := probeTopics[int(h1[3])%len(probeTopics)]
		secondary := probeServices[int(h1[4])%len(probeServices)]
		altTopic := probeTopics[int(h1[5])%len(probeTopics)]

		epoch := binary.BigEndian.Uint32(h1[6:10]) % 900000
		latencyMs := 10 + (binary.BigEndian.Uint16(h1[10:12]) % 4800)
		shardID := binary.BigEndian.Uint16(h1[12:14]) % 4096
		bytesCount := 4096 + (binary.BigEndian.Uint32(h1[14:18]) % 9500000)

		sigA := hex.EncodeToString(h1[18:28])
		sigB := hex.EncodeToString(h2[0:10])
		sigC := hex.EncodeToString(h2[10:18])

		fmt.Fprintf(&b,
			"[rec-%03d] service=%s.%s peer=%s region=%s state=%s topic=%s/%s shard=%04d epoch=%06d latency_ms=%d bytes=%d digest=%s-%s-%s\n",
			i, svc, topic, secondary, region, state, topic, altTopic, shardID, epoch, latencyMs, bytesCount, sigA, sigB, sigC,
		)
	}

	fmt.Fprintf(&b, "\n%s\n", probeInstruction)
	return b.String()
}

func deriveBlock(nonce string, idx int, salt byte) [32]byte {
	var buf [12]byte
	binary.BigEndian.PutUint64(buf[0:8], uint64(idx))
	buf[8] = salt
	h := sha256.New()
	h.Write([]byte(nonce))
	h.Write([]byte{0})
	h.Write(buf[:9])
	var out [32]byte
	h.Sum(out[:0])
	return out
}
