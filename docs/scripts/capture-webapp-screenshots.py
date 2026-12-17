"""Capture the screens on the Web app page (pages/guides/usage/web.mdx).

These want a workspace that looks lived in. Run a split Filament deployment
and the web UI as capture-guide-screenshots.py describes, then create a few
real sources, sinks and pipelines and run them several times. PIPELINE below
is the one opened for the canvas, History and Settings screens.

    python3 docs/scripts/capture-webapp-screenshots.py
"""
import asyncio, os, sys
from playwright.async_api import async_playwright
from PIL import Image

BASE = os.environ.get("FILAMENT_UI", "http://127.0.0.1:5174")
DOCS = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
OUT = os.path.join(DOCS, "images", "screenshots") + "/"
PIPELINE = os.environ.get("FILAMENT_PIPELINE", "orders-to-warehouse")


async def shot(pg, name):
    await pg.mouse.move(1445, 839)
    await pg.wait_for_timeout(400)
    path = OUT + name + ".png"
    await pg.screenshot(path=path)
    Image.open(path).convert("RGB").quantize(colors=256, method=Image.Quantize.MEDIANCUT, dither=Image.Dither.NONE).save(path, optimize=True)
    print("saved", name)


async def open_page(pg, path, wait_text):
    await pg.goto(BASE + path, wait_until="domcontentloaded")
    await pg.get_by_text(wait_text).first.wait_for(timeout=60000)
    await pg.wait_for_timeout(2500)


async def main():
    async with async_playwright() as p:
        browser = await p.chromium.launch()
        context = await browser.new_context(viewport={"width": 1446, "height": 840}, device_scale_factor=2)
        await context.add_init_script("localStorage.setItem('galaxy:theme','LIGHT')")
        pg = await context.new_page()
        try:
            await open_page(pg, "/observability", PIPELINE)
            await shot(pg, "webapp-observability")
            await open_page(pg, "/sources", "New source")
            await shot(pg, "webapp-sources")
            await open_page(pg, "/sources?connectorKind=1&flow=CREATE_CONNECTION", "PostgreSQL")
            await shot(pg, "webapp-catalog")
            # The Alchemy page leads with the same view. Its card reads Available only
            # when the server has GALAXY_ALCHEMY_SERVER_URL set and Alchemy answers.
            await shot(pg, "source-catalog-alchemy")
            await open_page(pg, "/pipelines", PIPELINE)
            await shot(pg, "webapp-pipelines")
            await pg.get_by_text(PIPELINE, exact=True).first.click()
            await pg.wait_for_url("**/canvas*", timeout=60000)
            await pg.get_by_role("button", name="Expand activity").wait_for(timeout=60000)
            await pg.wait_for_timeout(3000)
            await shot(pg, "webapp-canvas")
            await pg.get_by_role("button", name="Run").first.click()
            await pg.get_by_role("button", name="Run now").wait_for(timeout=30000)
            await pg.wait_for_timeout(1200)
            await shot(pg, "webapp-run")
            await pg.keyboard.press("Escape")
            await pg.wait_for_timeout(800)
            await pg.get_by_role("tab", name="History").or_(pg.get_by_role("link", name="History")).first.click()
            await pg.wait_for_timeout(3000)
            await pg.locator("tr", has_text="Completed").first.locator("button").first.click()
            await pg.wait_for_timeout(1500)
            await shot(pg, "webapp-history")
            await pg.get_by_role("tab", name="Settings").or_(pg.get_by_role("link", name="Settings")).first.click()
            await pg.wait_for_timeout(2500)
            await shot(pg, "webapp-settings")
        except Exception:
            await pg.screenshot(path="/tmp/capture-failed.png", scale="css")
            raise
        finally:
            await browser.close()


asyncio.run(main())
