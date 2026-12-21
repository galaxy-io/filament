#!/usr/bin/env python3
"""Run a disposable Postgres schema evolution demo against the local Filament build."""

import argparse
import json
import os
from pathlib import Path
import secrets
import signal
import socket
import subprocess
import tempfile
import time
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, Request, build_opener

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
ENGINE = os.getenv("CONTAINER_ENGINE", "docker")
LABEL = "io.galaxy.filament.schema-demo"
HTTP = build_opener(ProxyHandler({}))


def container(*args, sql=None):
    return subprocess.run(
        [ENGINE, *args], input=sql, text=True, check=True, stdout=subprocess.PIPE
    ).stdout.strip()


def query(cid, sql):
    return container("exec", "-i", cid, "psql", "-XqAt", "-v", "ON_ERROR_STOP=1",
                     "-U", "postgres", "-d", "postgres", sql=sql)


def migrate(name):
    # Resolve the labeled container to its immutable ID before executing SQL.
    cid = container("ps", "-q", "--no-trunc", "--filter", f"label={LABEL}=true",
                    "--filter", f"name=^/?{name}$")
    if len(cid) != 64:
        raise RuntimeError("No matching demo running. Start the demo first.")
    result = query(cid, (HERE / "v2.sql").read_text())
    print(result or "Migrated to version 2.")


def rpc(url, method, **body):
    req = Request(f"{url}/ingestion.v1.IngestionService/{method}",
                  data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    try:
        with HTTP.open(req, timeout=30) as response:
            return json.load(response)
    except HTTPError as exc:
        raise RuntimeError(f"{method} failed: {exc.read().decode()}") from exc


def configure(url, dsn, review):
    nodes = []
    for node, role, name in [("src", "SOURCE", "Sales"), ("dst", "SINK", "Warehouse")]:
        kind = f"CONNECTOR_KIND_{role}"
        config = {"dsn": dsn}
        if node == "src":
            config["schema"] = "public"
        conn = rpc(url, "CreateConnection", name=name, kind=kind,
                   connector="postgres", config=config)["connection"]
        nodes.append(dict(id=node, kind=kind, connectionId=conn["id"]))
    nodes[1]["config"] = {"schema": "warehouse", "schema_evolution": "safe_widen"}
    edges = [
        dict(fromNode="src", toNode="dst", resource=table,
             reviewSchema=review and table == "orders",
             readMode="READ_MODE_FULL",
             writeMode="WRITE_MODE_REPLACE")
        for table in ("orders", "invoices")
    ]
    edges[0].update(includePattern="*", reviewMatches=True)
    pipeline = rpc(url, "CreatePipeline", name="Sales warehouse")["pipeline"]["id"]
    graph = dict(nodes=nodes, edges=edges)
    rpc(url, "CreatePipelineVersion", pipelineId=pipeline, graph=graph)
    return pipeline, graph


def run_pipeline(url, pipeline, version):
    response = rpc(url, "RunPipeline", pipelineId=pipeline, clientToken=f"demo-v{version}")
    run = response["edgeRuns"][0]["run"]["id"]
    deadline = time.monotonic() + 90
    while time.monotonic() < deadline:
        snap = rpc(url, "GetRun", runId=run, includeSchemaHistory=True)["snapshot"]
        info = snap["run"]
        status = info.get("status")
        if status == "RUN_STATUS_COMPLETED":
            print(f"Version {version} completed. {info.get('alteredValues', 0)} altered values.")
            return snap
        if status in ("RUN_STATUS_FAILED", "RUN_STATUS_PARTIAL", "RUN_STATUS_CANCELED"):
            raise RuntimeError(f"Run {status}: {info.get('error')}")
        time.sleep(0.25)
    raise RuntimeError("Timed out waiting for the demo pipeline")


def check(url, name, cid, pipeline, graph):
    migrate(name)
    migrate(name)
    preview = rpc(url, "ValidatePipeline", previewSchema=True,
                  graph=dict(nodes=graph["nodes"], edges=graph["edges"][:1]))
    actions = preview["edges"][0].get("schemaPreview", [])
    print("Preview:", actions)
    if len(actions) != 3 or not all(any(action.startswith(prefix) for action in actions)
                                    for prefix in ("Widen customer", "Widen amount",
                                                   "Add nullable column region")):
        raise RuntimeError(f"Expected two widenings and one addition: {preview}")
    rpc(url, "CheckPipelineSchema", pipelineId=pipeline)
    if graph["edges"][0]["reviewSchema"]:
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            rows = rpc(url, "ListSchemaReviews", pipelineId=pipeline, pendingOnly=True)
            scans = {r["revision"]["resource"]: r["revision"] for r in rows.get("reviews", [])
                     if r.get("checkId") and not r.get("runId")}
            if set(scans) == {"orders", "orders_eu", "invoices_eu"}:
                break
            time.sleep(0.1)
        else:
            raise RuntimeError(f"Check did not open reviews before extraction {rows}")
        if query(cid, "SELECT count(*) FROM warehouse.orders;") != "3":
            raise RuntimeError("Metadata check changed the existing table")
    snap = run_pipeline(url, pipeline, 2)
    if graph["edges"][0]["reviewSchema"]:
        reviews = rpc(url, "ListSchemaReviews", pipelineId=pipeline, pendingOnly=True)
        pending = {r["revision"]["resource"]: r["revision"] for r in reviews["reviews"]}
        if set(pending) != {"orders", "orders_eu", "invoices_eu"}:
            raise RuntimeError(f"Unexpected pending tables {pending.keys()}")
        if query(cid, "SELECT count(*) FROM warehouse.orders;") != "3":
            raise RuntimeError("Pending review changed the existing table")
        if snap["run"].get("pendingResources") != ["orders"] or snap["run"].get("failedResources"):
            raise RuntimeError(f"Wrong review status {snap['run']}")
        changes = scans["orders"]["proposals"]
        if changes != pending["orders"]["proposals"]:
            raise RuntimeError("Scan and run produced different proposals")
        if len(changes) != 3 or not all(c.get("allowed") for c in changes):
            raise RuntimeError(f"Unexpected changes {changes}")
        edge = graph["edges"][0]
        edge["rejectedChanges"] = {c["column"]: c["token"] for c in changes}
        rpc(url, "CreatePipelineVersion", pipelineId=pipeline, graph=graph)
        rejected = rpc(url, "ListSchemaReviews", pipelineId=pipeline, pendingOnly=True)
        if any(r["revision"]["resource"] == "orders" for r in rejected.get("reviews", [])):
            raise RuntimeError("Rejected changes still in pending queue")
        edge["approvedChanges"] = edge.pop("rejectedChanges")
        rpc(url, "CreatePipelineVersion", pipelineId=pipeline, graph=graph)
        snap = run_pipeline(url, pipeline, 3)
        reviews = rpc(url, "ListSchemaReviews", pipelineId=pipeline, pendingOnly=True)
        if {r["revision"]["resource"] for r in reviews["reviews"]} != {"orders_eu", "invoices_eu"}:
            raise RuntimeError("Approved table still pending")
        journal = rpc(url, "ListSchemaReviews", pipelineId=pipeline, includeTransitions=True)
        for change in changes:
            entries = [p for p in reversed(journal.get("transitions", []))
                       if p.get("token") == change["token"]]
            if ([p["state"] for p in entries] != ["pending", "rejected", "approved", "applied"]
                    or len({p["proposalId"] for p in entries}) != 1
                    or entries[-1].get("runId") != snap["run"]["id"]):
                raise RuntimeError(f"Unexpected proposal lifecycle {entries}")
    history = {r["resource"]: r["outcome"] for r in snap["schemaHistory"]}
    if any(history.get(table) != "pending approval" for table in ("invoices_eu", "orders_eu")):
        raise RuntimeError(f"Unexpected discovery results: {history}")
    if int(snap["run"].get("alteredValues", 0)) != 2:
        raise RuntimeError("Expected two truncated promo codes")
    if not any(item["column"] == "promo" and item["rule"] == "text.length"
               and int(item["values"]) == 2
               for resource in snap["resources"] for item in resource.get("conformed", [])):
        raise RuntimeError("Missing promo truncation counts")
    result = query(cid, """
        SELECT count(*) = 5
           AND bool_or(customer = 'Silver Birch Trading' AND amount = 1234567.8912
                       AND promo = 'WINTER' AND region = 'East')
           AND to_regclass('warehouse.orders_eu') IS NULL
           AND to_regclass('warehouse.invoices_eu') IS NULL
        FROM warehouse.orders;
    """)
    if result != "t":
        raise RuntimeError("Unexpected destination rows or approval state")
    graph["edges"].append(dict(graph["edges"][1], resource="orders_eu"))
    rpc(url, "CreatePipelineVersion", pipelineId=pipeline, graph=graph)
    run_pipeline(url, pipeline, 4 if graph["edges"][0]["reviewSchema"] else 3)
    if query(cid, "SELECT count(*) = 1 AND to_regclass('warehouse.invoices_eu') IS NULL FROM warehouse.orders_eu;") != "t":
        raise RuntimeError("Expected only the approved new table to be copied")
    print("Demo checks passed.")


def serve(args, name, work):
    binary = work / "standalone"
    if not (ROOT / "ui/build/index.html").exists():
        subprocess.run(["just", "ui-build"], cwd=ROOT, check=True)
    print("Building the local Filament server...", flush=True)
    subprocess.run(["go", "build", "-tags", "embedui", "-o", binary, "./cmd/standalone"],
                   cwd=ROOT, check=True)
    addr = f"127.0.0.1:{args.port}"
    url = f"http://{addr}"
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", args.port))
    password = secrets.token_hex(18)
    cid = container("run", "-d", "--rm", "--name", name, "--label", LABEL + "=true",
                    "-e", f"POSTGRES_PASSWORD={password}", "-p", "127.0.0.1::5432",
                    "docker.io/library/postgres:16.15")
    try:
        for _ in range(90):
            try:
                container("exec", cid, "pg_isready", "-q", "-h", "127.0.0.1", "-U", "postgres")
                break
            except subprocess.CalledProcessError:
                time.sleep(0.5)
        else:
            raise RuntimeError("Postgres did not start")
        query(cid, (HERE / "v1.sql").read_text())
        host = container("port", cid, "5432/tcp")
        dsn = f"postgres://postgres:{password}@{host}/postgres?sslmode=disable"
        env = dict(os.environ, INGESTION_ADDR=addr, STORE_PATH=str(work / "demo.db"),
                   NATS_STORE_DIR=str(work / "nats"), CONNECTOR_SOURCES="postgres",
                   CONNECTOR_SINKS="postgres")
        with subprocess.Popen([binary], env=env, stdout=subprocess.DEVNULL) as server:
            try:
                for _ in range(120):
                    if server.poll() is not None:
                        raise RuntimeError("Filament exited during startup")
                    try:
                        rpc(url, "GetVersion")
                        break
                    except URLError:
                        time.sleep(0.25)
                else:
                    raise RuntimeError("Filament did not start")
                pipeline, graph = configure(url, dsn, args.review)
                baseline = run_pipeline(url, pipeline, 1)
                if int(baseline["run"].get("alteredValues", 0)) or query(
                    cid, "SELECT (SELECT count(*) FROM warehouse.orders) = 3 "
                         "AND (SELECT count(*) FROM warehouse.invoices) = 2;"
                ) != "t":
                    raise RuntimeError("Unexpected baseline data")
                if args.check:
                    check(url, name, cid, pipeline, graph)
                    return
                print(f"Open {url}/pipelines/{pipeline}/history")
                print(f"In another terminal run just schema-demo --migrate --port {args.port}")
                print("Press Ctrl+C here to stop and discard the demo.", flush=True)
                if server.wait():
                    raise RuntimeError("Filament stopped unexpectedly")
            finally:
                if server.poll() is None:
                    server.terminate()
    finally:
        container("stop", cid)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--port", type=int, default=8181, help="Filament UI port (default 8181)")
    parser.add_argument("--review", action="store_true", help="require review before changing orders")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--migrate", action="store_true", help="apply v2 to a running demo")
    modes.add_argument("--check", action="store_true", help="exercise both versions and exit")
    args = parser.parse_args()
    if not 1 <= args.port <= 65535:
        parser.error("choose a port between 1 and 65535")
    name = f"filament-schema-demo-{args.port}"
    if args.migrate:
        migrate(name)
        print("Open the Schema tab to review changes before starting the next run.")
        return
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with tempfile.TemporaryDirectory(prefix="filament-demo-") as work:
        serve(args, name, Path(work))


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        pass
    except (RuntimeError, OSError, subprocess.CalledProcessError) as error:
        raise SystemExit(str(error)) from None
