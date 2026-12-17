"""Capture the pipeline screens for the database guides.

These show real tables, so they need real sources. Run a local Filament and
the web UI as capture-screenshots.py describes, then create the connections
the GUIDES list below names with `filament source create` and
`filament sink create`. The sources must reach a database with `customers`,
`products`, `orders` and `order_events` tables. The sinks are only named in
the wizard and are never written to, so example values are enough. The two
MySQL CDC guides need `shop-mysql` created with `--source-replication cdc`,
and the ClickHouse guide needs it without, so capture those in two passes.

    python3 docs/scripts/capture-guide-screenshots.py            # every guide
    python3 docs/scripts/capture-guide-screenshots.py mysql      # guides whose name contains "mysql"
    python3 docs/scripts/capture-guide-screenshots.py webhooks   # the webhook guide, see webhooks() below

Each guide gets three images in docs/images/screenshots: the Select resources
step, the Configure delivery step and the new pipeline on its canvas. The
pipeline is deleted again afterwards.
"""
import asyncio, os, sys
from playwright.async_api import async_playwright
from PIL import Image

BASE = os.environ.get("FILAMENT_UI", "http://127.0.0.1:5174")
DOCS = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
OUT = os.path.join(DOCS, "images", "screenshots") + "/"
TABLES = ["customers", "order_events", "orders", "products"]

# guide, source, sink, tables, read mode, write mode, sink field, its value, pipeline name
GUIDES = [
    ("postgres-to-iceberg", "app-db", "lake", ["customers", "orders"], None, "Merge", "Namespace", "shop", "shop-to-lake"),
    ("postgres-to-bigquery", "app-db", "bigquery", ["customers", "orders"], None, "Merge", "Dataset", "shop", "shop-to-bigquery"),
    ("postgres-to-clickhouse", "shop-pg", "clickhouse", ["customers", "products", "orders"], "Full", "Replace", "Database", "shop", "shop-to-clickhouse"),
    ("mysql-to-clickhouse", "shop-mysql", "clickhouse", ["customers", "products", "orders"], "Full", "Replace", "Database", "shop", "shop-to-clickhouse"),
    ("postgres-to-clickhouse-incremental", "shop-pg", "clickhouse", ["orders"], "Incremental", "Upsert", "Database", "shop_live", "orders-to-clickhouse"),
    ("mysql-to-clickhouse-incremental", "shop-mysql", "clickhouse", ["orders"], "Incremental", "Upsert", "Database", "shop_live", "orders-to-clickhouse"),
    ("mysql-to-iceberg", "shop-mysql", "lake", ["customers", "orders"], None, "Merge", "Namespace", "shop", "shop-to-lake"),
    ("mysql-to-snowflake", "shop-mysql", "snowflake", ["customers", "orders"], None, "Merge", "Schema", "SHOP", "shop-to-snowflake"),
]


async def shot(pg, name):
    await pg.mouse.move(1445, 839)
    await pg.wait_for_timeout(300)
    path = OUT + name + ".png"
    await pg.screenshot(path=path)
    Image.open(path).convert("RGB").quantize(colors=256, method=Image.Quantize.MEDIANCUT, dither=Image.Dither.NONE).save(path, optimize=True)
    print("saved", name)


async def choose(pg, box, option):
    await box.click()
    await pg.wait_for_timeout(350)
    await pg.get_by_role("option", name=option).first.click()
    await pg.wait_for_timeout(350)


async def guide(pg, slug, source, sink, tables, read, write, field, value, name):
    await pg.goto(BASE + "/pipelines", wait_until="domcontentloaded")
    await pg.get_by_role("button", name="New pipeline").first.wait_for(timeout=60000)
    await pg.wait_for_timeout(1500)
    await pg.get_by_role("button", name="New pipeline").first.click()
    d = pg.locator("[role=dialog]").first
    await d.get_by_text("Choose connections").first.wait_for(timeout=30000)
    await pg.wait_for_timeout(1000)
    await d.get_by_text(source, exact=True).click()
    await d.get_by_text(sink, exact=True).click()
    await pg.wait_for_timeout(500)
    await pg.get_by_role("button", name="Next").click()

    # Select resources. Keep the guide's tables and open one to show its columns.
    await d.get_by_label("Select orders").wait_for(state="attached", timeout=60000)
    await pg.wait_for_timeout(1200)
    for table in TABLES:
        box = d.get_by_label(f"Select {table}")
        if (await box.is_checked()) != (table in tables):
            await box.click(force=True)
            await pg.wait_for_timeout(200)
    if read:
        for table in tables:
            row = d.locator("tr", has=pg.get_by_label(f"Select {table}"))
            boxes = row.locator("[role=combobox]")
            await choose(pg, boxes.nth(0), read)
            if read == "Incremental":
                await choose(pg, boxes.nth(1), "updated_at")
            await choose(pg, boxes.nth(await boxes.count() - 1), write)
    row = d.locator("tr", has=pg.get_by_label("Select orders"))
    await row.locator("td").last.click()
    await pg.wait_for_timeout(1500)
    await shot(pg, f"{slug}-resources")
    await pg.get_by_role("button", name="Close").last.click()
    await pg.wait_for_timeout(500)
    await pg.get_by_role("button", name="Next").click()

    # Configure delivery. Set the write mode and where the tables land.
    # The sink's card comes last, and a source can have a field of the same name.
    target = d.locator("label", has_text=field).last.locator("xpath=following::input[1]")
    await target.wait_for(timeout=30000)
    if not read:
        mode = d.locator("label", has_text="Write mode").first.locator('xpath=following::*[@role="combobox"][1]')
        await choose(pg, mode, write)
    await target.fill(value)
    await target.blur()
    await pg.evaluate("""(sink) => { const d = document.querySelector('[role=dialog]');
      const tag = [...d.querySelectorAll('*')].filter(e => e.children.length == 0 && e.textContent.trim() == 'Sink').pop();
      if (tag) tag.scrollIntoView({ block: 'center' }) }""", sink)
    await pg.wait_for_timeout(500)
    await shot(pg, f"{slug}-delivery")
    for _ in range(3):
        await pg.get_by_role("button", name="Next").click()
        try:
            await pg.wait_for_selector('[placeholder="Enter pipeline name..."]', timeout=5000)
            break
        except Exception:
            pass
    await d.locator("input").first.fill(name)
    await pg.wait_for_timeout(300)
    await pg.get_by_role("button", name="Create pipeline").click()
    await pg.wait_for_url("**/canvas*", timeout=60000)
    await pg.get_by_role("button", name="Expand activity").wait_for(timeout=60000)
    await pg.wait_for_timeout(3500)
    notice = pg.get_by_role("button", name="Dismiss")
    if await notice.count():
        await notice.first.click()
        await pg.wait_for_timeout(600)
    await shot(pg, f"{slug}-canvas")

    # Remove the pipeline so the next guide can reuse its name.
    pipeline = pg.url.split("/pipelines/")[1].split("/")[0]
    await pg.goto(f"{BASE}/pipelines/{pipeline}/settings", wait_until="domcontentloaded")
    await pg.get_by_role("button", name="Delete", exact=True).first.wait_for(timeout=60000)
    await pg.get_by_role("button", name="Delete", exact=True).first.click()
    await pg.wait_for_timeout(800)
    confirm = pg.locator("[role=dialog], [role=alertdialog]").last
    field_ = confirm.locator("input")
    if await field_.count():
        await field_.first.fill(name)
    await confirm.get_by_role("button", name="Delete").last.click()
    await pg.wait_for_timeout(2000)


# The signing key is real, so it is replaced with dots before any image is saved.
MASK = """(() => { let n = 0; const dots = '\u2022'.repeat(32);
  const secret = t => /^[A-Za-z0-9+\\/_=-]{32,}$/.test(t.trim()) && !/^[0-9a-f]{8}-[0-9a-f]{4}-/.test(t.trim());
  document.querySelectorAll('[role=dialog] input').forEach(e => { if (secret(e.value || '')) { e.value = dots; n++ } });
  return n })()"""


async def webhooks(pg):
    """The Webhooks to Iceberg guide. Needs a split deployment (server, control
    plane and worker on the PostgreSQL datastore with WEBHOOKS_ENABLED=true and
    WEBHOOK_PUBLIC_BASE_URL set), because the local engine has no continuous
    runs. It also needs a sink named `lake` and no source named `github-events`."""
    slug = "webhooks-to-iceberg"
    await pg.goto(BASE + "/sources?connectorKind=1&flow=CREATE_CONNECTION&connector=webhook", wait_until="domcontentloaded")
    await pg.wait_for_selector("[role=dialog] input", timeout=60000)
    await pg.wait_for_timeout(1200)
    await pg.evaluate("""(() => { document.querySelectorAll('[role=dialog] [role=status]').forEach(e => {
      if (/preview/.test(e.textContent)) e.parentElement.style.display = 'none' }) })()""")
    await pg.locator("[role=dialog] input").first.fill("github-events")
    await pg.get_by_role("button", name="Validate").click()
    await pg.get_by_role("button", name="Create connection").wait_for(timeout=30000)
    await shot(pg, f"{slug}-source")
    await pg.get_by_role("button", name="Create connection").click()
    await pg.get_by_text("I stored this key").wait_for(timeout=30000)
    await pg.wait_for_timeout(800)
    if not await pg.evaluate(MASK):
        raise SystemExit("the signing key was not masked, so nothing was saved")
    await shot(pg, f"{slug}-signing-key")
    await pg.get_by_text("I stored this key").click()
    await pg.get_by_role("button", name="Done").click()
    await pg.get_by_role("button", name="Create pipeline").first.wait_for(timeout=30000)
    await pg.wait_for_timeout(1200)
    await shot(pg, f"{slug}-connection")

    await pg.get_by_role("button", name="Create pipeline").first.click()
    d = pg.locator("[role=dialog]").last
    await d.get_by_text("lake", exact=True).wait_for(timeout=30000)
    await pg.wait_for_timeout(800)
    await d.get_by_text("lake", exact=True).click()
    await pg.wait_for_timeout(500)
    await shot(pg, f"{slug}-connections")
    await pg.get_by_role("button", name="Next").click()
    await pg.get_by_role("button", name="Add resource").first.wait_for(timeout=30000)
    await pg.wait_for_timeout(800)
    for name in ("issues", "pull_requests"):
        if await d.get_by_placeholder("orders...").count() == 0:
            await pg.get_by_role("button", name="Add resource").first.click()
            await pg.wait_for_timeout(600)
        await d.get_by_placeholder("orders...").fill(name)
        await pg.wait_for_timeout(300)
        if name == "issues":
            await shot(pg, f"{slug}-add-resource")
        await d.get_by_role("button", name="Add resource").last.click()
        await pg.wait_for_timeout(1000)
    await shot(pg, f"{slug}-resources")
    await pg.get_by_role("button", name="Next").click()
    target = d.locator("label", has_text="Namespace").first.locator("xpath=following::input[1]")
    await target.wait_for(timeout=30000)
    await target.fill("github")
    await target.blur()
    await pg.wait_for_timeout(400)
    await shot(pg, f"{slug}-delivery")
    for _ in range(3):
        await pg.get_by_role("button", name="Next").click()
        try:
            await pg.wait_for_selector('[placeholder="Enter pipeline name..."]', timeout=5000)
            break
        except Exception:
            pass
    await d.locator("input").first.fill("github-to-lake")
    await pg.get_by_role("button", name="Create pipeline").click()
    await pg.wait_for_url("**/canvas*", timeout=60000)
    await pg.get_by_role("button", name="Expand activity").wait_for(timeout=60000)
    await pg.wait_for_timeout(3500)
    notice = pg.get_by_role("button", name="Dismiss")
    if await notice.count():
        await notice.first.click()
        await pg.wait_for_timeout(600)
    await shot(pg, f"{slug}-canvas")

    await pg.goto(BASE + "/sources", wait_until="domcontentloaded")
    await pg.get_by_role("button", name="github-events").first.wait_for(timeout=60000)
    await pg.wait_for_timeout(1200)
    await pg.get_by_role("button", name="github-events").first.click(force=True)
    await pg.get_by_text("Copy URL").first.wait_for(timeout=30000)
    await pg.wait_for_timeout(1000)
    await shot(pg, f"{slug}-endpoints")


async def main():
    only = sys.argv[1] if len(sys.argv) > 1 else ""
    async with async_playwright() as p:
        browser = await p.chromium.launch()
        context = await browser.new_context(viewport={"width": 1446, "height": 840}, device_scale_factor=2)
        await context.add_init_script("localStorage.setItem('galaxy:theme','LIGHT')")
        page = await context.new_page()
        try:
            if only == "webhooks":
                await webhooks(page)
            for g in GUIDES:
                if only in g[0] and only != "webhooks":
                    await guide(page, *g)
        except Exception:
            await page.screenshot(path="/tmp/capture-failed.png", scale="css")
            raise
        finally:
            await browser.close()


asyncio.run(main())
