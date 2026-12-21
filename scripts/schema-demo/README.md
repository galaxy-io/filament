# Postgres schema demo

Use this to exercise table discovery, approvals, safe widening and conformance
with real data. It needs Python 3.9+, Docker and the usual Filament development
toolchain. The script builds the current standalone server with the local
`ui/build` assets. It runs `just ui-build` if those assets are missing. Run
`just ui-build` yourself to pick up later UI edits.

## UI development

From the repository root, start the demo and leave it running in terminal 1.

```sh
just schema-demo --review
```

Open the printed **Sales warehouse** link. For live UI edits, run the
following in terminal 2 and open the same pipeline path on the Vite origin
instead. Use a free port if 5174 is taken.

```sh
pnpm --dir ui install --frozen-lockfile
API_PROXY_TARGET=http://127.0.0.1:8181 pnpm --dir ui dev --port 5174
```

Open the pipeline's **Schema** tab. In another terminal, apply the source
migration. The demo server and Vite can stay running.

```sh
just schema-demo --migrate
```

Wait for the **Awaiting approval** banner to show three tables and choose
**Review changes**. The migration is safe to repeat. It does not start a run.

- Select **orders**. Open the menu beside customer and choose **Keep and conform**, **Widen** for
  amount and **Add column** for region. Alternatively use **Approve all**.
  Keep the wider amount because the new data exceeds the original required column's range.
- Approve **orders_eu** and leave **invoices_eu** pending.
- Select **Save** and start a new run. Keeping the original customer width
  results in four altered values. Approving both widenings results in two.
- Open **Tables** to change the policy or edit an existing table.
  Open **History** and choose **Run details** to compare the runs.

Press Ctrl+C in terminal 1 to discard the demo. Restart it for a fresh
baseline and use the new pipeline link. Stop Vite separately with Ctrl+C.

## Walkthrough without review of existing columns

1. Run `just schema-demo` from the repository root. Leave this terminal open.
2. Open the printed **Sales warehouse** link. The first run has three orders,
   two invoices and zero altered values. Open **Schema**, choose **History**, select **Run details** and expand orders.
3. In a second terminal run `just schema-demo --migrate`. Repeating the command
   is safe. It changes only the source and leaves the next run for you.
4. Refresh the canvas. Open the **orders** route and check **Schema preview**.
   The plan widens customer from varchar(12) to varchar(64), widens amount
   from numeric(8,2) to numeric(14,4) and adds the nullable region column.
   In **Schema**, leave orders_eu and invoices_eu pending.
5. Run the pipeline as configured. Expand the second run in **History**.
   Expect five orders, two invoices and no new destination tables.
   The two longer promo codes exceed the existing six-character
   limit because their source column is now unbounded text. **Altered** shows
   two changes for `orders.promo` under `text.length`.
6. Compare the two runs under **Schema**, **History**, **Run details**. Look for invoices_eu under
   **Pending approval**. Choose **Review changes**, approve orders_eu and save.
   Run again. Only orders_eu is added to the destination.
7. Press Ctrl+C in the first terminal to discard the demo. Start again for
   a new baseline.

The demo uses a dedicated loopback-only Postgres container with a random
password and host port. The source reads public and the sink writes warehouse.
The version marker lives in a separate demo schema. Filament serves the UI on
127.0.0.1 port 8181 with its own temporary SQLite and NATS stores. It does
not require `just infra` or `just dev`. For a different port use
`just schema-demo --review --port 8182` and pass the same port
with `--migrate` and in `API_PROXY_TARGET`.

## Automated check

With the demo stopped, run either check from the repository root.

```sh
just schema-demo --check --review
just schema-demo --check
```

Each check creates a fresh
fixture, verifies the baseline, applies the migration twice, checks the
read-only preview, checks for changes and runs version 2. With `--review`
it verifies that all three tables appear before extraction and that the
approval tokens still match after a run skips orders. It checks that each
column keeps its proposal ID through rejection, approval and application. It checks destination data, discovery,
approval and per-rule counts before cleaning up.
