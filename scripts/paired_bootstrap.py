# Paired bootstrap over per-query NDCG@10 between eval runs.
# usage: python -I scripts/paired_bootstrap.py <dir with train_*.json single-config reports>
# The first report (by filename order) is the baseline; others are compared to it.
import json, sys, glob, random
files = sorted(glob.glob(sys.argv[1] + "/train_*.json"))
runs = []
for f in files:
    r = json.load(open(f))["runs"][0]
    runs.append((r["config"], {q["query_id"]: q["ndcg_at_10"] for q in r["per_query"]}))
def name(c): return f"ident={c['identifiers']} camel={c['camel_case']}"
base_cfg, base = runs[0]
random.seed(1)
ids = sorted(base)
for cfg, other in runs[1:]:
    diff = [other[i] - base[i] for i in ids]
    mean = sum(diff) / len(diff)
    boots = sorted(sum(random.choice(diff) for _ in diff) / len(diff) for _ in range(5000))
    lo, hi = boots[int(.025 * 5000)], boots[int(.975 * 5000)]
    print(f"{name(cfg)} minus {name(base_cfg)}: mean diff {mean:+.4f}, 95% bootstrap CI [{lo:+.4f}, {hi:+.4f}], queries={len(diff)}, changed={sum(d != 0 for d in diff)}")
