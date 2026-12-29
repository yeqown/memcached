package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	mc "github.com/yeqown/memcached"
)

// Numeric flags carry positive decimal values. M carries a mode token,
// which is interpreted separately for arithmetic and storage.
func metaFlagNumber(flag string) (uint64, bool) {
	if !strings.Contains("CEFNORTJD", flag[:1]) {
		return 0, flag[0] == 'M' || len(flag) == 1
	}
	bits := 64
	if strings.Contains("FNRT", flag[:1]) {
		bits = 32
	}
	n, err := strconv.ParseUint(flag[1:], 10, bits)
	return n, err == nil && n != 0
}

func meta(ctx context.Context, c mc.Client, q Request) (*mc.MetaItem, string, error) {
	var get []mc.MetaGetOption
	var set []mc.MetaSetOption
	var del []mc.MetaDeleteOption
	var ar []mc.MetaArithmeticOption
	var debug []mc.MetaDebugOption
	key := []byte(q.Key)
	seen := make(map[byte]bool)
	allowed := map[string]string{"mg": "bcfhklOstuvENRT", "ms": "bcCEFIkOsTMN", "md": "bCEIkOTx", "ma": "bCENJDTMOtcvk", "me": "b"}
	delta := uint64(1)
	for _, f := range strings.Fields(q.Meta) {
		letter := f[0]
		bad := fmt.Errorf("invalid or duplicate %s flag: %s", q.Op, f)
		if seen[letter] || !strings.Contains(allowed[q.Op], f[:1]) {
			return nil, "", bad
		}
		seen[letter] = true
		n, valid := metaFlagNumber(f)
		if !valid {
			return nil, "", bad
		}
		switch letter {
		case 'b':
			decoded, e := base64.StdEncoding.DecodeString(q.Key)
			if e != nil || len(decoded) == 0 {
				return nil, "", bad
			}
			key = decoded
			get = append(get, mc.MetaGetFlagBinaryKey())
			set = append(set, mc.MetaSetFlagBinaryKey())
			del = append(del, mc.MetaDeleteFlagBinaryKey())
			ar = append(ar, mc.MetaArithmeticFlagBinaryKey())
			debug = append(debug, mc.MetaDebugFlagBinaryKey())
		case 'c':
			get = append(get, mc.MetaGetFlagReturnCAS())
			set = append(set, mc.MetaSetFlagReturnCAS())
			ar = append(ar, mc.MetaArithmeticFlagReturnCAS())
		case 'f':
			get = append(get, mc.MetaGetFlagReturnClientFlags())
		case 'h':
			get = append(get, mc.MetaGetFlagReturnHitBefore())
		case 'k':
			get = append(get, mc.MetaGetFlagReturnKey())
			set = append(set, mc.MetaSetFlagReturnKey())
			del = append(del, mc.MetaDeleteFlagReturnKey())
			ar = append(ar, mc.MetaArithmeticFlagReturnKey())
		case 'l':
			get = append(get, mc.MetaGetFlagReturnLastAccessedTime())
		case 't':
			get = append(get, mc.MetaGetFlagReturnTTL())
			ar = append(ar, mc.MetaArithmeticFlagReturnTTL())
		case 's':
			get = append(get, mc.MetaGetFlagReturnSize())
			set = append(set, mc.MetaSetFlagReturnSize())
		case 'u':
			get = append(get, mc.MetaGetFlagDontBumpLRU())
		case 'v':
			get = append(get, mc.MetaGetFlagReturnValue())
			ar = append(ar, mc.MetaArithmeticFlagReturnValue())
		case 'O':
			get = append(get, mc.MetaGetFlagOpaque(n))
			set = append(set, mc.MetaSetFlagOpaque(n))
			del = append(del, mc.MetaDeleteFlagOpaque(n))
			ar = append(ar, mc.MetaArithmeticFlagOpaque(n))
		case 'T':
			get = append(get, mc.MetaGetFlagUpdateRemainingTTL(n))
			set = append(set, mc.MetaSetFlagTTL(n))
			del = append(del, mc.MetaDeleteFlagUpdateTTL(n))
			ar = append(ar, mc.MetaArithmeticFlagUpdateTTL(n))
		case 'E':
			get = append(get, mc.MetaGetFlagNewCAS(n))
			set = append(set, mc.MetaSetFlagNewCAS(n))
			del = append(del, mc.MetaDeleteFlagNewCAS(n))
			ar = append(ar, mc.MetaArithmeticFlagNewCAS(n))
		case 'C':
			set = append(set, mc.MetaSetFlagCompareCAS(n))
			del = append(del, mc.MetaDeleteFlagCompareCAS(n))
			ar = append(ar, mc.MetaArithmeticFlagCompareCAS(n))
		case 'N':
			get = append(get, mc.MetaGetFlagVivifyOnMiss(n))
			set = append(set, mc.MetaSetFlagAutoVivify(n))
			ar = append(ar, mc.MetaArithmeticFlagAutoCreate(n))
		case 'F':
			set = append(set, mc.MetaSetFlagClientFlags(uint32(n)))
		case 'R':
			get = append(get, mc.MetaGetFlagWinForRecache(n))
		case 'I':
			set = append(set, mc.MetaSetFlagInvalidate())
			del = append(del, mc.MetaDeleteFlagInvalidate())
		case 'x':
			del = append(del, mc.MetaDeleteFlagRemoveValueOnly())
		case 'D':
			delta = n
		case 'J':
			ar = append(ar, mc.MetaArithmeticFlagInitialValue(n))
		case 'M':
			if q.Op == "ma" {
				switch f {
				case "MI":
					ar = append(ar, mc.MetaArithmeticFlagModeSwitch(mc.MetaArithmeticModeIncr))
				case "MD":
					ar = append(ar, mc.MetaArithmeticFlagModeSwitch(mc.MetaArithmeticModeDecr))
				default:
					return nil, "", bad
				}
			} else {
				m, ok := map[string]mc.MetaSetOption{"MS": mc.MetaSetFlagModeSwitch(mc.MetaSetModeSet), "ME": mc.MetaSetFlagModeSwitch(mc.MetaSetModeAdd), "MR": mc.MetaSetFlagModeSwitch(mc.MetaSetModeReplace), "MA": mc.MetaSetFlagModeSwitch(mc.MetaSetModeAppend), "MP": mc.MetaSetFlagModeSwitch(mc.MetaSetModePrepend)}[f]
				if !ok {
					return nil, "", bad
				}
				set = append(set, m)
			}
		}
	}
	if seen['J'] && !seen['N'] {
		return nil, "", fmt.Errorf("J requires N")
	}
	var item *mc.MetaItem
	var err error
	switch q.Op {
	case "mg":
		item, err = c.MetaGet(ctx, key, get...)
	case "ms":
		item, err = c.MetaSet(ctx, key, q.Value, set...)
	case "ma":
		item, err = c.MetaArithmetic(ctx, key, delta, ar...)
	case "md":
		item, err = c.MetaDelete(ctx, key, del...)
	case "me":
		d, e := c.MetaDebug(ctx, key, debug...)
		if e != nil {
			return nil, "", e
		}
		b, e := json.MarshalIndent(d, "", "  ")
		return nil, string(b), e
	case "mn":
		return nil, "MN", c.MetaNoOp(ctx)
	}
	if err != nil {
		return nil, "", err
	}
	return item, formatMeta(q.Key, item, seen), nil
}

func formatMeta(key string, item *mc.MetaItem, seen map[byte]bool) string {
	var b strings.Builder
	if seen['k'] {
		fmt.Fprintf(&b, "k   %s\n", key)
	}
	for _, v := range []struct {
		code  byte
		name  string
		value any
	}{
		{'c', "CAS", item.CAS}, {'f', "Flags", item.Flags}, {'h', "Hit before", item.HitBefore}, {'l', "Last access (s)", item.LastAccessedTime}, {'s', "Size (B)", item.Size}, {'t', "TTL (s)", item.TTL}, {'O', "Opaque", item.Opaque},
	} {
		if seen[v.code] {
			fmt.Fprintf(&b, "%c   %-18s %v\n", v.code, v.name, v.value)
		}
	}
	if item.Won {
		b.WriteString("W   Won\n")
	}
	if item.Stale {
		b.WriteString("X   Stale\n")
	}
	if item.AlreadyWon {
		b.WriteString("Z   Already won\n")
	}
	if seen['v'] {
		fmt.Fprintf(&b, "\n%s", strconv.Quote(string(item.Value)))
	}
	return b.String()
}
