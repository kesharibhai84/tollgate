"""Stage 4: do 401 answers take the same time whether a key is unknown or revoked?

Inserts N revoked keys straight into Postgres, makes N random unknown and N
malformed keys, sends each once (interleaved, so machine noise hits all
groups alike), and prints latency percentiles per group. Every key is used
once, so unknown and revoked keys each cost a real Postgres lookup (no
cache). The inserted keys are deleted at the end.

    make up && go run ./cmd/mockllm -addr 127.0.0.1:8081 &   (8082, 8083 too)
    DATABASE_URL=... go run ./cmd/gateway -config config/local.yaml &
    python3 scripts/auth/key_timing.py
"""
import hashlib, os, secrets, statistics, subprocess, time, urllib.request, urllib.error, random
B62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
def rnd(n): return "".join(secrets.choice(B62) for _ in range(n))
def key(): return "sk-gw-" + rnd(8) + "_" + rnd(43)
N = int(os.environ.get("N", 300))
GATEWAY = os.environ.get("GATEWAY_URL", "http://127.0.0.1:8080")
PSQL = ["docker", "exec", "-i", os.environ.get("PG_CONTAINER", "tollgate-postgres-1"), "psql", "-q", "-U", "tollgate", "-d", "tollgate"]
unknown = [key() for _ in range(N)]
revoked = [key() for _ in range(N)]
malformed = ["sk-gw-" + rnd(20) for _ in range(N)]
rows = ",".join("('timing-test','%s',decode('%s','hex'),'timing',now())" % (k[6:14], hashlib.sha256(k.encode()).hexdigest()) for k in revoked)
sql = "INSERT INTO tenants (id) VALUES ('timing-test') ON CONFLICT DO NOTHING; INSERT INTO api_keys (tenant_id,prefix,key_hash,name,revoked_at) VALUES " + rows + ";"
subprocess.run(PSQL, input=sql.encode(), check=True)
body = b'{"model":"mock-model","messages":[{"role":"user","content":"hi"}]}'
def hit(k):
    req = urllib.request.Request(GATEWAY + "/v1/chat/completions", data=body, headers={"Authorization":"Bearer "+k,"Content-Type":"application/json"})
    t = time.perf_counter()
    try: urllib.request.urlopen(req).read(); code = 200
    except urllib.error.HTTPError as e: e.read(); code = e.code
    return (time.perf_counter()-t)*1e6, code
for _ in range(20): hit(malformed[0])  # warm up connections
res = {"unknown":[], "revoked":[], "malformed":[]}
order = [(n,k) for n,ks in (("unknown",unknown),("revoked",revoked),("malformed",malformed)) for k in ks]
random.shuffle(order)
for name,k in order:
    us, code = hit(k)
    assert code == 401, (name, code)
    res[name].append(us)
for name,v in res.items():
    q = statistics.quantiles(v, n=100)
    print(f"{name:10} n={len(v)} p50={statistics.median(v):6.0f} us  p90={q[89]:6.0f} us")
subprocess.run(PSQL, input=b"DELETE FROM api_keys WHERE tenant_id='timing-test'; DELETE FROM tenants WHERE id='timing-test';", check=True)
