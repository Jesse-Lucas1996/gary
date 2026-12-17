// Scripted browser check of the dashboard against a throwaway hub (scripts/dashboard-check.sh starts it, with the
// logins admin and nick, the orchestrator orch-jesse in #orch-jesse with admin, and the worker opus-9 in #other).
//   1. Unread, sync and sound, with admin signed in on a "phone" and a "laptop" and nick on a third browser:
//      an orchestrator post counts 1 everywhere and chimes once on each of admin's two devices (never for nick, who
//      isn't in the room); reading it on the phone's desk home clears the laptop too (count, badge, pop-up), never
//      nick's; with the page hidden it stays unread and pops up; a worker's post only counts, silently; the tab
//      title never shows a number.
//   2. Usage: the numbers beside the meters, header (desktop) and More menu (landscape phone), with screenshots.
// Env: GARY_URL, GARY_BIN, OUT (screenshot dir). Needs playwright (NODE_PATH) and Node 20+.
import { createRequire } from "node:module";
import { execFileSync } from "node:child_process";
const { chromium } = createRequire(import.meta.url)("playwright"); // CommonJS lookup, so NODE_PATH works

const url = process.env.GARY_URL, bin = process.env.GARY_BIN, out = process.env.OUT;
let failures = 0;
const check = (label, ok, got) => {
  console.log(`${ok ? "PASS" : "FAIL"} ${label}${got !== undefined ? ` (${JSON.stringify(got)})` : ""}`);
  if (!ok) failures++;
};
const post = (room, from, body) => execFileSync(bin, ["post", room, "--from", from, body], { env: process.env });
const sleep = ms => new Promise(r => setTimeout(r, ms));
const settle = () => sleep(2500); // the dashboard polls every second; the other device needs a poll after the read

const browser = await chromium.launch();
const usage = {
  five_hour: { percent: 41, resets_at: new Date(Date.now() + 3 * 3600e3).toISOString() },
  seven_day: { percent: 83, resets_at: new Date(Date.now() + 4 * 86400e3).toISOString() },
  stale: true, at: new Date(Date.now() - 12 * 60e3).toISOString(),
  codex: { at: new Date().toISOString(), primary: { label: "5h", percent: 12 }, secondary: { label: "week", percent: 53 } },
};

async function open(user, viewport, hash) {
  const ctx = await browser.newContext({ viewport });
  const login = await ctx.request.post(url + "/login", { form: { username: user, password: user + "-password-1" } });
  if (login.status() >= 400) throw new Error(`login ${user}: ${login.status()}`);
  await ctx.route("**/api/usage", r => r.fulfill({ contentType: "application/json", body: JSON.stringify(usage) }));
  await ctx.addInitScript(() => {
    // Record the app badge, pop-ups and chimes; let the test hide and show the page.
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
// What a device shows: the in-page unread number (the Rooms count, "hot" when it is unread), the badge, the title.
const view = page => page.evaluate(() => ({
  unread: document.getElementById("c-rooms").classList.contains("hot") ? +document.getElementById("c-rooms").textContent : 0,
  badge: window.__badge.at(-1) ?? 0, title: document.title, beeps: window.__beeps,
  notes: window.__notes.map(n => ({ tag: n.tag, closed: n.closed })),
}));
const go = (page, hash) => page.evaluate(h => (location.hash = h), hash);

// 1) unread, sync, sound
{
  const phone = (await open("admin", { width: 844, height: 390 }, "#agents")).page;
  const laptop = (await open("admin", { width: 1280, height: 800 }, "#agents")).page;
  const nick = (await open("nick", { width: 1280, height: 800 }, "#agents")).page;
  let p = await view(phone), l = await view(laptop), n = await view(nick);
  check("nothing unread at first", p.unread === 0 && l.unread === 0 && n.unread === 0, [p.unread, l.unread, n.unread]);

  post("orch-jesse", "orch-jesse", "first: are you there?");
  await settle();
  p = await view(phone); l = await view(laptop); n = await view(nick);
  check("an orchestrator post counts 1 on both of admin's devices", p.unread === 1 && l.unread === 1, [p.unread, l.unread]);
  check("app badge 1", p.badge === 1 && l.badge === 1, [p.badge, l.badge]);
  check("the tab title never shows a number", p.title === "gary dashboard" && l.title === "gary dashboard", [p.title, l.title]);
  check("one chime on each of admin's devices (chimes are per device)", p.beeps === 1 && l.beeps === 1, [p.beeps, l.beeps]);
  check("no chime for nick, who isn't in the room", n.beeps === 0, n.beeps);
  check("nick counts it too (unread is every room)", n.unread === 1, n.unread);
  check("no pop-up while the pages are visible", p.notes.length + l.notes.length === 0, [p.notes, l.notes]);

  await go(phone, "#desk");
  await settle();
  p = await view(phone); l = await view(laptop); n = await view(nick);
  check("read on the phone's desk home: phone 0", p.unread === 0 && p.badge === 0, [p.unread, p.badge]);
  check("and the laptop syncs: 0 and badge cleared", l.unread === 0 && l.badge === 0, [l.unread, l.badge]);
  check("nick's count is his own: still 1", n.unread === 1, n.unread);

  const pb0 = p.beeps, lb0 = l.beeps;
  post("orch-jesse", "orch-jesse", "second, while the phone shows the chat");
  await settle();
  p = await view(phone); l = await view(laptop);
  check("an orchestrator post in the chat on screen still chimes, once per device", p.beeps === pb0 + 1 && l.beeps === lb0 + 1, [p.beeps, l.beeps]);
  check("and is read at once (phone and laptop 0)", p.unread === 0 && l.unread === 0, [p.unread, l.unread]);

  await laptop.evaluate(() => window.__hide(true));
  await phone.evaluate(() => window.__hide(true));
  post("orch-jesse", "orch-jesse", "third, both pages hidden");
  await settle();
  p = await view(phone); l = await view(laptop);
  check("pages hidden: it stays unread", p.unread === 1 && l.unread === 1, [p.unread, l.unread]);
  check("a pop-up shows on the hidden pages", l.notes.some(x => x.tag === "gary-orch-jesse" && !x.closed), l.notes);
  await phone.evaluate(() => window.__hide(false)); // Jesse picks up the phone, which is on the desk home
  await settle();
  p = await view(phone); l = await view(laptop);
  check("read on the phone: the hidden laptop's count goes to 0", p.unread === 0 && l.unread === 0, [p.unread, l.unread]);
  check("and the laptop's pop-up is closed", l.notes.filter(x => x.tag === "gary-orch-jesse").every(x => x.closed), l.notes);

  const before = (await view(phone)).beeps + (await view(laptop)).beeps, notes0 = l.notes.length;
  post("other", "opus-9", "a worker's post in a room not opened");
  await settle();
  p = await view(phone); l = await view(laptop);
  check("a worker's post counts 1", p.unread === 1 && l.unread === 1, [p.unread, l.unread]);
  check("silently: no chime", p.beeps + l.beeps === before, [p.beeps, l.beeps]);
  check("and no pop-up on the hidden laptop", l.notes.length === notes0, l.notes);
  check("the title still has no number", l.title === "gary dashboard", l.title);
}

// 2) usage numbers
{
  const { ctx, page } = await open("admin", { width: 1440, height: 900 }, "#desk");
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
  const { ctx, page } = await open("admin", { width: 844, height: 390 }, "#desk");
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
// 3) the task board's Waiting group (task #202)
{
  const task = (body, ...status) => {
    const id = JSON.parse(execFileSync(bin, ["task", "new", "--to", "opus-9", "--from", "orch-jesse", "--json", body],
      { env: process.env })).id;
    if (status.length) execFileSync(bin, ["task", "status", String(id), ...status, "--from", "opus-9"], { env: process.env });
    return id;
  };
  task("MBR: swing feels late on the phone");
  task("gary: unread counts on the desk home", "doing");
  task("MBR: Hands reach 5.0", "waiting", "--on", "orch-jesse's review");
  task("MBR: phone play of build 93", "waiting", "--on", "the real phone (phone-real lock)");
  task("Analytics Ctx types", "done", "--result", "fixed in 03992028");
  await sleep(1200);
  for (const [name, viewport] of [["desktop", { width: 1440, height: 900 }], ["phone-landscape", { width: 844, height: 390 }]]) {
    const { ctx, page } = await open("admin", viewport, "#desk");
    const board = await page.evaluate(() => [...document.querySelectorAll("#dk-board .dk-col h3")].map(h => h.textContent));
    check(`${name}: board columns Open, Waiting, Doing, Done`, board.join("|") === "OPEN · 1|WAITING · 2|DOING · 1|DONE · 1", board);
    const why = await page.evaluate(() => [...document.querySelectorAll("#dk-board .waiting .for")].map(e => e.textContent));
    check(`${name}: each waiting card says what for`, why.length === 2 && why.every(w => w.startsWith("waiting for: ")), why);
    const state = await page.evaluate(() => document.getElementById("dk-orchstate").textContent);
    check(`${name}: the desk's counts keep waiting apart from running`, /1 task running · 2 waiting/.test(state), state);
    await page.locator("#dk-board").scrollIntoViewIfNeeded();
    await page.locator("#dk-board").screenshot({ path: `${out}/board-${name}.png` });
    await page.screenshot({ path: `${out}/board-${name}-page.png` });
    await ctx.close();
  }
}

await browser.close();
console.log(failures ? `${failures} FAILED` : "dashboard check: all passed");
process.exit(failures ? 1 : 0);
