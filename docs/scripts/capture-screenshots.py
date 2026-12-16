"""Capture the web app screenshots used in these docs.

Every image is the full app window at 1446 by 840, saved at 2x, in the light
theme. The script drives a local Filament that has no connections yet, so
start from an empty state:

    filament down; rm ~/.config/filament/filament.db; filament up --detach
    cd ui && pnpm install && pnpm exec vite --port 5174   # proxies the API on 8080
    python3 docs/scripts/capture-screenshots.py          # everything
    python3 docs/scripts/capture-screenshots.py forms    # only the connection forms

It creates a Sample Generator source, a stdout sink and one pipeline, runs it
and saves each screen a page uses to docs/images/screenshots. Screens that
need a real database or a SaaS account are not covered here.
"""
import asyncio, glob, os, re, sys
from playwright.async_api import async_playwright

BASE = os.environ.get("FILAMENT_UI", "http://127.0.0.1:5174")
DOCS = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
OUT = os.path.join(DOCS, "images", "screenshots") + "/"
NAME = "Enter connection name..."
# The notice that a connector is in preview is left out of the form screenshots.
HIDE_PREVIEW = """(() => { let hidden = 0;
  document.querySelectorAll('[role=dialog] [role=status]').forEach(e => {
    if (/preview/.test(e.textContent)) { e.parentElement.style.display = 'none'; hidden++ } });
  return hidden })()"""
BOTTOM = """(() => { const d = document.querySelector('[role=dialog]');
  [...d.querySelectorAll('*')].filter(e => e.scrollHeight > e.clientHeight + 20 && getComputedStyle(e).overflowY != 'visible')
    .forEach(e => e.scrollTop = e.scrollHeight) })()"""


def referenced():
    """The screenshot names that some page uses."""
    pages = glob.glob(os.path.join(DOCS, "pages", "**", "*.mdx"), recursive=True)
    return set(re.findall(r"/images/screenshots/([\w\-]+)\.png", " ".join(open(p).read() for p in pages)))


USED = referenced()


async def shot(pg, name):
    """Save one screen. A name no page uses is skipped, so the folder holds only what the docs show."""
    if name not in USED:
        return
    await pg.mouse.move(1445, 839)
    await pg.wait_for_timeout(300)
    path = OUT + name + ".png"
    await pg.screenshot(path=path)
    # 256 colors is visually the same for these screens and about 60% smaller.
    from PIL import Image
    image = Image.open(path).convert("RGB")
    image.quantize(colors=256, method=Image.Quantize.MEDIANCUT, dither=Image.Dither.NONE).save(path, optimize=True)
    print("saved", name)


async def go(pg, path, text=None):
    await pg.goto(BASE + path, wait_until="domcontentloaded")
    await pg.wait_for_selector("text=Observability", timeout=60000)
    if text:
        await pg.wait_for_selector(f"text={text}", timeout=60000)
    await pg.wait_for_timeout(1500)


async def open_form(pg, kind, connector):
    await go(pg, f"/observability?connectorKind={kind}&flow=CREATE_CONNECTION&connector={connector}")
    await pg.wait_for_selector(f'[role=dialog] input[placeholder="{NAME}"]', timeout=60000)
    await pg.wait_for_timeout(600)
    await pg.evaluate(HIDE_PREVIEW)
    await pg.wait_for_timeout(200)
    return pg.locator("[role=dialog]")


async def pick(pg, dialog, label, option):
    box = dialog.locator("label", has_text=label).first.locator('xpath=following::*[@role="combobox"][1]')
    await box.click()
    await pg.wait_for_timeout(350)
    await pg.get_by_role("option", name=option).first.click()
    await pg.wait_for_timeout(500)


async def fill(pg, dialog, fields):
    for placeholder, value in fields:
        await dialog.get_by_placeholder(placeholder, exact=True).fill(value)
    await dialog.locator("input").first.blur()
    await pg.wait_for_timeout(400)


async def connect(pg, kind, search, name):
    """Create a connection that has no settings beyond its name."""
    await go(pg, f"/observability?connectorKind={kind}&flow=CREATE_CONNECTION")
    await pg.wait_for_selector("[role=dialog] input", timeout=60000)
    await pg.wait_for_timeout(2500)
    await pg.locator("[role=dialog] input").first.fill(search)
    await pg.wait_for_timeout(900)


async def step(pg, action, column, output):
    await pg.get_by_role("button", name="Add step").first.click()
    await pg.wait_for_timeout(1000)
    boxes = pg.locator("[role=dialog] [role=combobox]")
    await boxes.nth(0).click()
    await pg.wait_for_timeout(400)
    await pg.get_by_role("option", name=action, exact=True).click()
    await pg.wait_for_timeout(400)
    await boxes.nth(1).click()
    await pg.wait_for_timeout(400)
    await pg.get_by_role("option", name=column, exact=True).click()
    await pg.wait_for_timeout(400)
    await pg.locator("[role=dialog] input[placeholder]").last.fill(output)
    await pg.wait_for_timeout(1500)


async def run_now(pg):
    await pg.get_by_role("button", name="Run", exact=True).click()
    await pg.wait_for_timeout(800)
    await pg.get_by_role("button", name="Run now").click()
    await pg.wait_for_timeout(5000)


def connector_pages():
    """Each connector page that shows its connection form, with the connector ID its CLI tab uses."""
    for folder, kind in (("sources", 1), ("sinks", 2)):
        for path in sorted(glob.glob(os.path.join(DOCS, "pages", "connectors", folder, "*.mdx"))):
            text = open(path).read()
            slug = os.path.basename(path)[:-4]
            name = f"form-{folder[:-1]}-{slug}"
            match = re.search(r"--(?:source|sink)-connector ([\w@.\-]+)", text)
            if match and name + ".png" in text:
                yield kind, match.group(1), name


async def capture(pg):
    # First run, before anything exists.
    await go(pg, "/observability", "Run your first pipeline")
    await shot(pg, "empty-observability")

    # Catalogs.
    await connect(pg, 1, "", "")
    await shot(pg, "source-catalog")
    await pg.locator("[role=dialog] input").first.fill("sample")
    await pg.wait_for_timeout(900)
    await shot(pg, "source-catalog-sample")
    await pg.get_by_role("button", name="Connect", exact=True).first.click(force=True)
    await pg.wait_for_timeout(1500)
    await pg.locator("[role=dialog] input").first.fill("demo")
    await pg.get_by_role("button", name="Validate").click()
    await pg.wait_for_selector("text=Connected", timeout=30000)
    await shot(pg, "sample-connection-validated")
    await pg.get_by_role("button", name="Create connection").click()
    await pg.wait_for_timeout(3000)

    await connect(pg, 2, "", "")
    await shot(pg, "sink-catalog")
    await pg.locator("[role=dialog] input").first.fill("clickhouse")
    await pg.wait_for_timeout(900)
    await shot(pg, "sink-catalog-clickhouse")
    await pg.locator("[role=dialog] input").first.fill("stdout")
    await pg.wait_for_timeout(900)
    await pg.get_by_role("button", name="Connect", exact=True).first.click(force=True)
    await pg.wait_for_timeout(1500)
    await pg.locator("[role=dialog] input").first.fill("console")
    await pg.get_by_role("button", name="Validate").click()
    await pg.wait_for_selector("text=Connected", timeout=30000)
    await pg.get_by_role("button", name="Create connection").click()
    await pg.wait_for_timeout(3000)

    # The New pipeline wizard.
    await go(pg, "/observability", "Run your first pipeline")
    await pg.get_by_role("button", name="New pipeline").last.click()
    await pg.wait_for_selector("text=Choose connections", timeout=30000)
    await pg.wait_for_timeout(1500)
    await shot(pg, "pipeline-choose-connections")
    await pg.get_by_role("button", name="Next").click()
    await pg.wait_for_selector("text=Write mode", timeout=30000)
    await pg.wait_for_timeout(1000)
    for index in (1, 3):
        await pg.locator("[role=dialog] [role=combobox]").nth(index).click()
        await pg.wait_for_timeout(400)
        await pg.get_by_role("option", name="Replace").click()
        await pg.wait_for_timeout(400)
    await shot(pg, "pipeline-select-resources")
    await pg.get_by_role("button", name="Next").click()
    await pg.wait_for_selector('[placeholder="Enter Rows..."]', timeout=30000)
    await pg.get_by_placeholder("Enter Rows...").fill("5")
    await pg.wait_for_timeout(400)
    await pg.get_by_placeholder("Enter Rows...").blur()
    await shot(pg, "pipeline-configure-delivery")
    for _ in range(3):
        await pg.get_by_role("button", name="Next").click()
        try:
            await pg.wait_for_selector('[placeholder="Enter pipeline name..."]', timeout=5000)
            break
        except Exception:
            pass
    await pg.locator("[role=dialog] input").first.fill("demo-to-console")
    await pg.wait_for_timeout(400)
    await shot(pg, "pipeline-name")
    await pg.get_by_role("button", name="Create pipeline").click()
    await pg.wait_for_url("**/canvas*", timeout=60000)
    await pg.get_by_role("button", name="Expand activity").wait_for(timeout=60000)
    await pg.wait_for_timeout(3500)
    pipeline = pg.url.split("/pipelines/")[1].split("/")[0]
    await shot(pg, "pipeline-canvas")

    # Run it.
    await pg.get_by_role("button", name="Run", exact=True).click()
    await pg.wait_for_timeout(1000)
    await shot(pg, "run-dialog")
    await pg.keyboard.press("Escape")
    await pg.wait_for_timeout(500)
    await pg.get_by_role("button", name="Expand activity").click()
    await pg.wait_for_timeout(3000)
    await run_now(pg)
    await pg.wait_for_selector("text=run.completed", timeout=30000)
    # A shorter Activity panel keeps the pipeline centered.
    await pg.mouse.move(833, 515)
    await pg.mouse.down()
    await pg.mouse.move(833, 600, steps=8)
    await pg.mouse.move(833, 660, steps=8)
    await pg.mouse.up()
    await pg.wait_for_timeout(600)
    await pg.get_by_role("button", name="Reset view").click()
    await pg.wait_for_timeout(1200)
    await shot(pg, "canvas-activity")

    await go(pg, f"/pipelines/{pipeline}/history", "Completed")
    await shot(pg, "history-one-run")
    await pg.mouse.click(245, 169)
    await pg.wait_for_timeout(1200)
    await shot(pg, "history-run-detail")

    # Lists and the dashboard.
    await go(pg, "/pipelines", "demo-to-console")
    await shot(pg, "pipelines-list")
    await go(pg, "/observability", "Most records")
    await shot(pg, "observability")
    await go(pg, "/sources", "demo")
    await shot(pg, "sources-list")
    await go(pg, "/sinks", "console")
    await shot(pg, "sinks-list")
    await go(pg, f"/pipelines/{pipeline}/settings", "Delete pipeline")
    await shot(pg, "pipeline-settings")

    # Transformations. The steps are not saved.
    await go(pg, f"/pipelines/{pipeline}/canvas", "demo-to-console")
    await pg.wait_for_timeout(2500)
    await pg.get_by_text("users", exact=True).first.click()
    await pg.wait_for_selector("text=Resources", timeout=30000)
    await pg.wait_for_timeout(800)
    await pg.locator("text=users").last.click()
    await pg.wait_for_selector("text=Transformations", timeout=30000)
    await pg.wait_for_timeout(800)
    await pg.get_by_role("button", name="Add step").click()
    await pg.wait_for_timeout(1000)
    await pg.locator("[role=dialog] [role=combobox]").nth(0).click()
    await pg.wait_for_timeout(600)
    await shot(pg, "transform-actions")
    await pg.keyboard.press("Escape")
    await pg.wait_for_timeout(300)
    await pg.locator("[role=dialog]").get_by_role("button", name="Cancel").click()
    await pg.wait_for_timeout(500)
    await step(pg, "Rename", "resource", "source_table")
    await shot(pg, "transform-add-step")
    await pg.locator("[role=dialog]").get_by_role("button", name="Add step").click()
    await pg.wait_for_timeout(1500)
    await step(pg, "Uppercase", "source_table", "table_upper")
    await pg.locator("[role=dialog]").get_by_role("button", name="Add step").click()
    await pg.wait_for_timeout(1500)
    await shot(pg, "transform-panel")
    await pg.get_by_role("button", name="Undo").click()
    await pg.wait_for_timeout(800)

    await forms(pg)


async def forms(pg):
    # Connection forms with example values. None of them is submitted.
    db = [(NAME, "production"), ("Enter Host...", "db.internal"), ("Enter Username...", "filament"),
          ("Enter Password...", "example-password"), ("Enter Database Name...", "app")]
    d = await open_form(pg, 1, "postgres")
    await fill(pg, d, db)
    await shot(pg, "postgres-form")
    await pick(pg, d, "Replication", "Change Data Capture")
    await pg.evaluate(BOTTOM)
    await pg.wait_for_timeout(400)
    await shot(pg, "postgres-form-cdc")
    # The guides create the publication by hand, so Filament does not manage it.
    await d.get_by_text("Manage Publication").first.click()
    await pg.wait_for_timeout(500)
    await fill(pg, d, [("Enter Publication...", "filament")])
    await pg.evaluate(BOTTOM)
    await pg.wait_for_timeout(400)
    await shot(pg, "postgres-form-publication")

    d = await open_form(pg, 1, "mysql")
    await fill(pg, d, db)
    await pick(pg, d, "Replication", "Change Data Capture")
    await pg.evaluate(BOTTOM)
    await pg.wait_for_timeout(400)
    await shot(pg, "mysql-form-cdc")

    d = await open_form(pg, 1, "kafka")
    await fill(pg, d, [(NAME, "events")])
    brokers = d.locator("label", has_text="Brokers").first.locator("xpath=following::input[1]")
    for broker in ("broker-1.internal:9092", "broker-2.internal:9092"):
        await brokers.fill(broker)
        await brokers.press("Enter")
        await pg.wait_for_timeout(150)
    await d.get_by_text("Enable TLS with system-trusted").first.click()
    await pick(pg, d, "Sasl Mechanism", "SCRAM-SHA-512")
    await fill(pg, d, [("Enter Sasl Username...", "filament"), ("Enter Sasl Password...", "example-password")])
    await shot(pg, "kafka-form")

    for kind, connector, name, fields in [
        (1, "stripe", "stripe-form", [(NAME, "stripe"), ("Enter API Key...", "rk_live_example")]),
        (1, "hubspot", "hubspot-form", [(NAME, "hubspot"), ("Enter API Key...", "pat-na1-example")]),
        (2, "bigquery", "bigquery-form", [(NAME, "bigquery"), ("Enter Project ID...", "my-project"), ("Enter Location...", "US")]),
    ]:
        d = await open_form(pg, kind, connector)
        await fill(pg, d, fields)
        await shot(pg, name)

    # One empty form for each connector page.
    for kind, connector, name in connector_pages():
        d = await open_form(pg, kind, connector)
        await fill(pg, d, [(NAME, connector.replace("_", "-"))])
        await shot(pg, name)


async def main():
    os.makedirs(OUT, exist_ok=True)
    async with async_playwright() as p:
        browser = await p.chromium.launch()
        context = await browser.new_context(viewport={"width": 1446, "height": 840}, device_scale_factor=2)
        await context.add_init_script("localStorage.setItem('galaxy:theme','LIGHT')")
        page = await context.new_page()
        try:
            # `forms` retakes only the connection forms and needs no empty state.
            await (forms(page) if sys.argv[1:] == ["forms"] else capture(page))
        except Exception:
            await page.screenshot(path="/tmp/capture-failed.png")
            raise
        finally:
            await browser.close()


asyncio.run(main())
