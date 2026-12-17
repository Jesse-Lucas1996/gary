// Scripted browser check of the dashboard against a throwaway hub (scripts/dashboard-check.sh starts it).
//   1. Unread: a new post in orch-jesse counts 1 (title, app badge); opening Jesse's desk home, where that chat is
//      shown, reads it (count 0, badge cleared, its notification closed); with the page hidden it stays 1, and
//      no beep for a post in the chat that is open in front of you. A room nobody opened still counts.
//   2. Usage: screenshots of the header (desktop) and the More menu (landscape phone) with the numbers.
// Env: GARY_URL, GARY_TOKEN, GARY_BIN, OUT (screenshot dir). Needs playwright (NODE_PATH).
import { createRequire } from "node:module";
import { execFileSync } from "node:child_process";
const { chromium } = createRequire(import.meta.url)("playwright"); // CommonJS lookup, so NODE_PATH works

const url = process.env.GARY_URL, token = process.env.GARY_TOKEN, bin = process.env.GARY_BIN, out = process.env.OUT;
let failures = 0;
const check = (label, ok, got) => {
  console.log(`${ok ? "PASS" : "FAIL"} ${label}${got !== undefined ? ` (${JSON.stringify(got)})` : ""}`);
  if (!ok) failures++;
};
const post = (room, body) => execFileSync(bin, ["post", room, "--from", "orch-jesse", body], { env: process.env });
const sleep = ms => new Promise(r => setTimeout(r, ms));

const browser = await chromium.launch();
const usage = {
  five_hour: { percent: 41, resets_at: new Date(Date.now() + 3 * 3600e3).toISOString() },
  seven_day: { percent: 83, resets_at: new Date(Date.now() + 4 * 86400e3).toISOString() },
  stale: true, at: new Date(Date.now() - 12 * 60e3).toISOString(),
  codex: { at: new Date().toISOString(), primary: { label: "5h", percent: 12 }, secondary: { label: "week", percent: 53 } },
};

async function open(viewport, hash) {
  const ctx = await browser.newContext({ viewport, extraHTTPHeaders: { Authorization: "Bearer " + token } });
  await ctx.route("**/api/usage", r => r.fulfill({ contentType: "application/json", body: JSON.stringify(usage) }));
  await ctx.addInitScript(() => {
    // Record the app badge, notifications and beeps; let the test hide and show the page.
    window.__badge = [];
    navigator.setAppBadge = n => (window.__badge.push(n), Promise.resolve());
    navigator.clearAppBadge = () => (window.__badge.push(0), Promise.resolve());
    Object.defineProperty(navigator, "serviceWorker", { value: undefined });
    window.__notes = [];
    window.Notification = class {
      static permission = "granted";
      static requestPermission() { return Promise.resolve("granted"); }
      constructor(title, opts) { this.title = title; this.tag = opts.tag; this.closed = false; window.__notes.push(this); }
      close() { this.closed = true; }
    };
    window.__beeps = 0;
    window.AudioContext = class {
      constructor() { this.currentTime = 0; this.state = "running"; this.destination = {}; }
      createOscillator() { window.__beeps += 0.5; return { frequency: {}, connect: x => x, start() {}, stop() {} }; }
      createGain() { const g = { setValueAtTime() {}, exponentialRampToValueAtTime() {} }; return { gain: g, connect: x => x }; }
    };
    let hidden = false;
    Object.defineProperty(document, "visibilityState", { get: () => (hidden ? "hidden" : "visible") });
    window.__hide = h => { hidden = h; document.dispatchEvent(new Event("visibilitychange")); };
  });
  const page = await ctx.newPage();
  await page.goto(url + "/" + hash);
  await page.waitForFunction(() => document.title.includes("gary"));
  await sleep(1500);
  return { ctx, page };
}
const title = page => page.evaluate(() => document.title);
const badge = page => page.evaluate(() => window.__badge.at(-1));
const settle = () => sleep(1800); // the dashboard polls every second

// 1) unread
{
  const { ctx, page } = await open({ width: 1280, height: 800 }, "#agents");
  check("nothing unread at first", (await title(page)) === "gary dashboard", await title(page));
  post("orch-jesse", "first: are you there?");
  await settle();
  check("a new post in orch-jesse counts 1", (await title(page)) === "(1) gary dashboard", await title(page));
  check("app badge 1", (await badge(page)) === 1, await badge(page));

  await page.evaluate(() => (location.hash = "#desk"));
  await settle();
  check("opened on Jesse's desk home: count 0", (await title(page)) === "gary dashboard", await title(page));
  check("app badge cleared", (await badge(page)) === 0, await badge(page));

  const beeps0 = await page.evaluate(() => window.__beeps);
  post("orch-jesse", "second, while you read the desk");
  await settle();
  check("a post in the chat in front of you: no count", (await title(page)) === "gary dashboard", await title(page));
  check("and no beep", (await page.evaluate(() => window.__beeps)) === beeps0, await page.evaluate(() => window.__beeps));

  await page.evaluate(() => window.__hide(true));
  post("orch-jesse", "third, page hidden");
  await settle();
  check("page hidden: the post stays unread", (await title(page)) === "(1) gary dashboard", await title(page));
  const notes = await page.evaluate(() => window.__notes.map(n => ({ tag: n.tag, closed: n.closed })));
  check("a notification was shown for it", notes.some(n => n.tag === "gary-orch-jesse" && !n.closed), notes);
  await page.evaluate(() => window.__hide(false));
  await settle();
  check("page shown again on the desk: count 0", (await title(page)) === "gary dashboard", await title(page));
  const closed = await page.evaluate(() => window.__notes.filter(n => n.tag === "gary-orch-jesse").every(n => n.closed));
  check("its notification is closed once read", closed);

  post("other", "a room nobody opened");
  await settle();
  check("a post in a room not opened still counts", (await title(page)) === "(1) gary dashboard", await title(page));
  await ctx.close();
}

// 2) usage numbers
{
  const { ctx, page } = await open({ width: 1440, height: 900 }, "#desk");
  const text = await page.evaluate(() => document.getElementById("meters").innerText.replace(/\s+/g, " "));
  check("header shows 'Claude week 83%' with its age", /Claude week ?83%, 12m ago/.test(text), text);
  check("header shows the 5h number", /Claude 5h ?41%/.test(text), text);
  const red = await page.evaluate(() => getComputedStyle(document.querySelector(".meter.hot .pct")).color);
  const plain = await page.evaluate(() => getComputedStyle(document.querySelector(".meter:not(.hot) .pct")).color);
  check("80% and over is red, under 80 is not", red !== plain, { red, plain });
  await page.locator("header").first().screenshot({ path: out + "/usage-desktop.png" });
  await page.screenshot({ path: out + "/usage-desktop-full.png" });
  await ctx.close();
}
{
  const { ctx, page } = await open({ width: 844, height: 390 }, "#desk");
  const visible = await page.evaluate(() => getComputedStyle(document.getElementById("meters")).display);
  await page.click("#more-btn");
  await sleep(300);
  const text = await page.evaluate(() => document.getElementById("menu-usage").innerText.replace(/\s+/g, " "));
  check("phone More menu shows the numbers", /Claude week ?83%, 12m ago/.test(text) && /Codex week ?53%/.test(text), text);
  check("landscape phone: the meters move from the header to More", visible === "none", visible);
  const wide = await page.evaluate(() => document.documentElement.scrollWidth - innerWidth);
  check("landscape phone: nothing wider than the screen", wide <= 0, wide);
  await page.screenshot({ path: out + "/usage-phone-landscape.png" });
  await ctx.close();
}
await browser.close();
console.log(failures ? `${failures} FAILED` : "dashboard check: all passed");
process.exit(failures ? 1 : 0);
