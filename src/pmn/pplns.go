package pmn

import (
	"fmt"
	"math/big"
	"sort"
)

var h18TierWeights = [...]int64{45, 60, 75, 85, 95, 250, 280, 540}
var h14TierWeights = [...]int64{60, 70, 80, 90, 100}

// WeightedWork counts expected trials at the accepted target, scaled by the
// proven model tier in percentage points. Keeping the scale avoids floats.
func WeightedWork(target *big.Int, tier uint32, h18 bool) (*big.Int, error) {
	weights := h14TierWeights[:]
	if h18 {
		weights = h18TierWeights[:]
	}
	if tier >= uint32(len(weights)) || target.Sign() <= 0 || target.BitLen() > 256 {
		return nil, fmt.Errorf("invalid target or verified tier %d", tier)
	}
	numerator := new(big.Int).Lsh(big.NewInt(weights[tier]), 256)
	denominator := new(big.Int).Add(target, big.NewInt(1))
	return numerator.Quo(numerator, denominator), nil
}

type Preview struct {
	Anchor       int64    `json:"anchor"`
	WindowWork   string   `json:"window_work"`
	IncludedWork string   `json:"included_work"`
	Reward       uint64   `json:"reward_sompi,string"`
	Credits      []Credit `json:"credits"`
}

type Credit struct {
	Wallet string `json:"wallet"`
	Work   string `json:"weighted_work"`
	Amount uint64 `json:"amount_sompi,string"`
}

func allocate(workByWallet map[string]*big.Int, total *big.Int, reward uint64) []Credit {
	type portion struct {
		credit    Credit
		remainder *big.Int
	}
	portions := make([]portion, 0, len(workByWallet))
	rewardInt := new(big.Int).SetUint64(reward)
	unassigned := reward
	for wallet, work := range workByWallet {
		product := new(big.Int).Mul(work, rewardInt)
		amount, remainder := new(big.Int).QuoRem(product, total, new(big.Int))
		portions = append(portions, portion{Credit{Wallet: wallet, Work: work.String(), Amount: amount.Uint64()}, remainder})
		unassigned -= amount.Uint64()
	}
	// Use the largest remainders for the final atomic units, with stable ties.
	sort.Slice(portions, func(i, j int) bool {
		if cmp := portions[i].remainder.Cmp(portions[j].remainder); cmp != 0 {
			return cmp > 0
		}
		return portions[i].credit.Wallet < portions[j].credit.Wallet
	})
	credits := make([]Credit, 0, len(portions))
	for i, p := range portions {
		if uint64(i) < unassigned {
			p.credit.Amount++
		}
		credits = append(credits, p.credit)
	}
	return credits
}
