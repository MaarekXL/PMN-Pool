package keryxstratum

import (
	"bytes"
	"context"
	"encoding/hex"
	"strings"
	"time"

	"github.com/keryx-labs/keryx-stratum-bridge/src/keryxrpc/keryxwire"
	"github.com/keryx-labs/keryx-stratum-bridge/src/pmn"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

func (sh *shareHandler) processCandidates(ctx context.Context, submit func(*keryxwire.RpcBlock) (*keryxwire.SubmitBlockResponseMessage, error), logger *zap.SugaredLogger) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		read, cancel := context.WithTimeout(ctx, 3*time.Second)
		candidate, err := sh.ledger.ClaimCandidate(read)
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.Warnw("PMN candidate queue unavailable", "error", err)
		}
		if ctx.Err() != nil {
			return
		}
		if candidate != nil {
			status := pmn.CandidateRejected
			block := new(keryxwire.RpcBlock)
			if err := proto.Unmarshal(candidate.Data, block); err == nil && block.Header != nil {
				if hash, err := PostPomBlockHash(block); err == nil && bytes.Equal(hash, candidate.Hash) {
					started := time.Now()
					response, err := submit(block)
					observePMNLatency("block_submit", started)
					status = pmnCandidateStatus(response, err)
				}
			}
			if status != "" {
				write, cancel := context.WithTimeout(ctx, 3*time.Second)
				completed, err := sh.ledger.CompleteCandidate(write, *candidate, status)
				cancel()
				if err != nil && ctx.Err() == nil {
					logger.Warnw("PMN could not persist candidate status", "error", err)
				}
				if completed {
					if status == pmn.CandidateAccepted {
						sh.overall.BlocksFound.Add(1)
					}
					pmnBlockDelivery.WithLabelValues(string(status)).Inc()
					logger.Infow("PMN candidate status", "hash", hex.EncodeToString(candidate.Hash), "status", status)
				}
			} else {
				pmnBlockDelivery.WithLabelValues("retry").Inc()
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-sh.candidateReady:
		}
	}
}

func pmnCandidateStatus(response *keryxwire.SubmitBlockResponseMessage, err error) pmn.CandidateStatus {
	if err != nil || response == nil || response.RejectReason == keryxwire.SubmitBlockResponseMessage_IS_IN_IBD {
		return ""
	}
	if response.Error != nil && strings.Contains(response.Error.Message, "ErrDuplicateBlock") {
		return pmn.CandidateKnown
	}
	if response.Error != nil || response.RejectReason != keryxwire.SubmitBlockResponseMessage_NONE {
		return pmn.CandidateRejected
	}
	return pmn.CandidateAccepted
}
