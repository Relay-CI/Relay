"""Time warm Station rollouts through an existing proxy, including HTTP checks."""
import argparse
import http.client
import json
import statistics
import time
import importlib.util
from pathlib import Path

spec = importlib.util.spec_from_file_location("startup", Path(__file__).with_name("bench-startup.py"))
startup = importlib.util.module_from_spec(spec)
spec.loader.exec_module(startup)

def ready(agent_port, path):
    conn = http.client.HTTPConnection("127.0.0.1", agent_port, timeout=2)
    try:
        conn.request("HEAD", path)
        return conn.getresponse().status == 204
    finally:
        conn.close()

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", required=True)
    parser.add_argument("--daemon", required=True, type=int)
    parser.add_argument("--port", default=38020, type=int)
    args = parser.parse_args()
    def post(path, **body):
        return startup.agent(args.daemon, path, body)

    snapshot = "roll-" + str(time.time_ns())
    post("/build-dockerfile", dockerfile=args.directory+"/Dockerfile",
         context_dir=args.directory+"/rootfs", snapshot_name=snapshot)
    proxy = snapshot+"-edge"
    samples = []
    try:
        for i in range(11):
            name = snapshot+"-slot"
            port = args.port + i + 1
            start = time.perf_counter()
            try:
                result = json.loads(post("/container/run",app=name,net_mode="host",image=snapshot,port=port))
                endpoint = "/container/running?id="+result["id"]+"&probe=http&path=/"
                while not ready(args.daemon,endpoint):
                    if time.perf_counter()-start > 5:
                        raise TimeoutError("readiness")
                    time.sleep(.005)
                probe = time.perf_counter()
                post("/proxy/swap" if i else "/proxy/start",app=proxy,port=args.port,
                     active_upstream="127.0.0.1:"+str(port),active_slot="green" if i%2 else "blue")
                while not startup.check(args.port):
                    if time.perf_counter()-start > 10:
                        raise TimeoutError("proxy")
                    time.sleep(.005)
                ms = round(1000*(time.perf_counter()-start),2)
                print(i,"ready",round(1000*(probe-start),2),"routed",ms,flush=True)
                if i:
                    samples.append(ms)
                assert ready(args.daemon,"/proxy/running?app="+proxy)
            finally:
                post("/container/stop",app=name)
    finally:
        post("/proxy/stop",app=proxy)
    print("median ms", statistics.median(samples))

if __name__ == "__main__":
    main()
