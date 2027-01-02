// Opt-in live test. Run with playwright-core and sqlite3 available. Set
// SERVER_BIN, CORE_CMD and CHROME_BIN to absolute paths. SEED is an operator-
// provided test executable that configures a Codex provider in TEST_CHAT_DIR.
// Set PERMISSIONS=1 to run the permission exercise instead. Uses model allowance and public weather calls. No existing project is used.
import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import { once } from "node:events";

import { mkdtemp, rm } from "node:fs/promises";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { randomUUID } from "node:crypto";
import { setTimeout as delay } from "node:timers/promises";
import { chromium } from "playwright-core";

const socket = createServer().listen(0, "127.0.0.1");
await once(socket, "listening");
const port = String(socket.address().port);
const baseURL = "http://127.0.0.1:" + port;
socket.close();
await once(socket, "close");
const root = await mkdtemp(join(tmpdir(), "apteva-browser-"));
let server, browser, page;
async function start(binary = process.env.SERVER_BIN) {
  server = spawn(binary, [], {
    cwd: root,
    stdio: "ignore",
    env: {
      PATH: process.env.PATH,
      HOME: root,
      APTEVA_HOME: root,
      DB_PATH: join(root, "test.db"),
      DATA_DIR: join(root, "data"),
      APTEVA_BIND: "127.0.0.1",
      PORT: port,
      APTEVA_REGISTRATION: "open",
      APTEVA_BOOT_META_AGENTS: "0",
      CORE_CMD: process.env.CORE_CMD,
      APPS_DIR: join(root, "integrations"),
      APTEVA_ALLOW_PRIVATE_INTEGRATION_HOSTS: "1",

      NO_PROXY: "localhost,127.0.0.1",
    },
  });
  for (let i = 0; i < 150; i++) {
    if (server.exitCode !== null) throw Error("Server exited during startup");
    if (
      await fetch(baseURL + "/api/auth/status").then(
        (r) => r.ok,
        () => false,
      )
    )
      return;
    await delay(100);
  }
  throw Error("Server was not ready");
}
async function stop() {
  if (server && server.exitCode === null && server.signalCode === null) {
    server.kill();
    await once(server, "exit");
  }
}
try {
  // Optional upgrade test: queue the first request with the previous server.
  await start(process.env.PERMISSIONS ? process.env.PREVIOUS_SERVER_BIN : undefined);
  browser = await chromium.launch({ executablePath: process.env.CHROME_BIN });
  page = await (await browser.newContext({ baseURL })).newPage();
  page.setDefaultTimeout(65000);
  const errors = [];
  page.on("pageerror", (err) => errors.push(err.message));
  const snap = async (tag, both = false) => {
    for (const [label, width, height] of [["desktop", 1360, 852], ...(both ? [["phone", 390, 844]] : [])]) {
      await page.setViewportSize({ width, height });
      await delay(400);
      assert.equal(
        await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
        true,
        tag + " overflows " + label,
      );
      if (process.env.SHOTS) await page.screenshot({ path: join(process.env.SHOTS, tag + "-" + label + ".png") });
    }
    await page.setViewportSize({ width: 1360, height: 852 });
  };
  const api = async (path, data) => {
    const response = await page.request.fetch("/api" + path, { method: data ? "POST" : "GET", data });
    assert.ok(response.ok(), path + " returned " + response.status());
    return response.json();
  };
  const credentials = { email: "operator@example.test", password: randomUUID() + "Ap1!" };
  await api("/auth/register", credentials);
  await api("/auth/login", credentials);
  const { project_id: project } = await api("/auth/onboarding/status");
  assert.ok(project);
  const system = "/projects/" + project + "/system";
  const button = (name) => page.getByRole("button", { name, exact: true });
  {
    await page.goto("/");
    await button("Skip for now").click();
    await page.getByRole("link", { name: "Connect your AI" }).waitFor();
    assert.equal(new URL(page.url()).pathname, "/conversations");
    assert.equal((await api("/agents?project_id=" + project))?.length ?? 0, 0);
    console.log("Skipping provider opened Chat without creating agents");
  }
  const child = spawn(process.env.SEED, ["-test.run=^TestLocalChatFixture$"], {
    env: { ...process.env, TEST_CHAT_DIR: root },
    stdio: "ignore",
  });
  assert.equal((await once(child, "exit"))[0], 0);

  const a = await api("/agents", {
    name: "Planner",
    project_id: project,
    directive: process.env.PERMISSIONS
      ? "Use the connected weather tool for fresh weather requests. Make one lookup per request, wait for required approval and report the temperature and observation time. If refused, stop."
      : "Help me plan my day and write messages. Keep it short and ask me if anything’s unclear.",
    mode: "cautious",
    start: true,
    include_channels: false,
    bound_app_install_ids: [],
  });
  await page.goto("/integrations?project=" + project);
  page.setDefaultTimeout(15000);
  await button("Add integration").click();
  await page.getByLabel("Search integrations", { exact: true }).fill("OpenMeteo");
  await page.getByText("OpenMeteo", { exact: true }).first().click();
  await page.locator("form input[required]").first().fill("OpenMeteo");
  await page.getByRole("checkbox", { name: /Expose tools/ }).check();
  await button("Connect").click();
  await button("Continue to agent access").waitFor();
  const before = await api(system);

  assert.equal(Object.keys(before.definition.bindings.capabilities).length, 1);
  assert.equal(before.definition.agents.planner.capabilities?.length ?? 0, 0);
  const items = page.locator("label").filter({ hasText: "get_current_weather" }).locator("input[type=checkbox]");
  for (const input of await page
    .locator("label")
    .filter({ hasText: /get_|search_/ })
    .locator("input[type=checkbox]")
    .all())
    await input.uncheck();
  await items.first().check();
  await button("Continue to agent access").click();
  await page.getByRole("checkbox", { name: "Planner" }).check();
  if (process.env.PERMISSIONS) await page.getByLabel("Approval preset").selectOption("learn");
  else await page.getByLabel("All tools").selectOption("ask");
  await snap("access", true);
  await button("Review access").click();
  await button("Apply access").click();
  await page.getByText("Agent access saved.").waitFor({ timeout: 30000 });

  const flow = process.env.PERMISSIONS
    ? async ({page,api,project,agent,executions,restart}) =>
        (await import("./permission_review.mjs")).permissionReview(page,api,project,agent,executions,restart)
    : workFlow;
  await flow({
    page,
    api,
    project,
    agent: a.id,
    restart: async () => {
      await stop();
      await start();
      await api("/auth/login", credentials);
    },
    executions: () =>
      Number(
        execFileSync(
          "sqlite3",
          [join(root, "test.db"), "select count(*) from integration_usage_events where app_slug='openmeteo-weather'"],
          { encoding: "utf8" },
        ),
      ),
  });
  assert.deepEqual(errors, []);
} finally {
  await browser?.close();
  await stop();
  await rm(root, { recursive: true, force: true });
}

async function workFlow({ page, api, project, agent, restart, executions }) {
  const sys = "/projects/" + project + "/system";
  const items = async () => (await api(sys + "/work")).items;
  const pending = async () => (await api(sys + "/requests")).requests || [];
  const until = async (label, fn) => {
    for (let i = 0; i < 130; i++) {
      if (await fn()) return;
      await delay(900);
    }
    console.log(
      (await items()).map((x) => [x.title, x.status, x.result?.slice(0, 100), x.problem, x.waiting]),
      (await pending()).map((x) => [x.work_id, x.message]),
    );
    throw Error(label);
  };
  const create = (title, message) =>
    api(sys + "/work", { action: "create", agent: "planner", title, message, key: title.toLowerCase() });
  const [one, two, three] = await Promise.all([
    create(
      "Paris",
      "Look up the current weather in Paris, France with the weather tool. Return the temperature in Celsius.",
    ),
    create(
      "Madrid",
      "Look up the current weather in Madrid, Spain with the weather tool. Return the temperature in Celsius.",
    ),
    create(
      "Venue",
      "Write an invitation for Friday. The meeting location is essential. Ask the owner for the missing venue via an Inbox free-text question first (no form or choices). Wait for the answer. Do not send anything externally.",
    ),
  ]);
  const ids = [one.id, two.id, three.id];
  const requests = async () => (await pending()).filter((x) => ids.includes(x.work_id));
  await until("three distinct requests", async () => (await requests()).length === 3);
  const [yes, no, question] = await Promise.all(
    ids.map(async (id) => (await requests()).find((x) => x.work_id === id)),
  );
  assert.ok(yes.approval && no.approval && !question.approval);
  assert.equal(executions(), 0);
  const news = await api(sys + "/news?inbox=1");
  assert.equal(news.unread[agent] ?? 0, 0, "Work must not add unread Chat messages");
  assert.ok((await items()).every((x) => x.status === "waiting"));
  console.log("PASS concurrent approval and question links, no lookups before approval");
  const state = async () => (await api("/agents?project_id=" + project)).find((x) => x.id === agent).status;
  await api("/agents/" + agent + "/stop", {});
  await until("stop", async () => (await state()) === "stopped");
  await restart();
  if ((await state()) === "stopped") await api("/agents/" + agent + "/start", {});
  await until("restart", async () => (await state()) === "running");
  assert.deepEqual((await requests()).map((x) => x.id).sort(), [yes.id, no.id, question.id].sort());
  console.log("PASS server and agent restart");
  const open = async (item) => {
    await page.goto("/work?project=" + project + "&item=" + item.id);
    await page.getByRole("heading", { name: item.title, exact: true }).waitFor();
  };
  const fit = async () => {
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
  };
  const button = (name) => page.getByRole("button", { name, exact: true });
  const dashboard = "/dashboard?project=" + project;
  await page.goto(dashboard);
  for (const name of ["Work", "Upcoming"]) {
    await button("Add widget").click();
    await page.getByLabel("Search widgets or apps").fill(name);
    await button("Add " + name).click();
    await button("Add").click();
    await page.getByRole("heading", { name, exact: true }).first().waitFor();
  }
  await page.reload();
  await page
    .locator('a[href*="item=' + one.id + '"]')
    .first()
    .waitFor();
  await page.getByText("No upcoming runs.").first().waitFor();
  await fit();
  await page
    .locator('a[href*="item=' + one.id + '"]')
    .first()
    .click();
  await page.getByRole("heading", { name: "Paris", exact: true }).waitFor();
  console.log("PASS dashboard widgets persisted, work link restored");
  await page.goto("/work?project=" + project);
  await page.getByRole("button", { name: /Paris/ }).waitFor();
  assert.equal(await page.getByText("Recent approvals").count(), 0);
  assert.equal(await page.getByText("Needs you").count(), 0);
  await button("Upcoming").click();
  await page.getByText("No upcoming runs.").waitFor();
  await button("Open").click();
  await page.getByRole("button", { name: /Venue/ }).waitFor();
  if (process.env.SHOTS) await page.screenshot({ path: join(process.env.SHOTS, "work.png") });
  const history = await api(sys + "/interactions?mine=1&agent_id=" + agent + "&conversation=default");
  assert.ok(!history.interactions.some((x) => ids.includes(x.work_id)));
  await page.setViewportSize({ width: 375, height: 812 });
  await open(three);
  await page.locator("article article button").first().click();
  await page.getByLabel("Your answer").fill("Cedar Hall");
  await fit();
  await button("Send answer").click();
  await until("question cleared", async () => !(await requests()).some((x) => x.id === question.id));
  await open(two);
  await page.locator("article article button").first().click();
  await button("Approve").waitFor();
  await fit();
  await button("Reject").click();
  await until("rejected", async () => !(await requests()).some((x) => x.id === no.id));
  assert.equal(executions(), 0);
  await open(one);
  await page.locator("article article button").first().click();
  await button("Approve").click();
  console.log("PASS mobile work review, rejection and reply");
  await until("all finished", async () => (await items()).every((x) => ["done", "failed"].includes(x.status)));
  await page.goto("/work?project=" + project + "&view=history");
  await page.getByRole("button", { name: /Paris/ }).waitFor();
  await page.getByRole("button", { name: /Madrid/ }).waitFor();
  await fit();
  const all = await items();
  assert.match(all.find((x) => x.id === three.id).result, /Cedar Hall/i);
  assert.match(all.find((x) => x.id === one.id).result, /°|Celsius/i);
  assert.equal(executions(), 1);
  assert.equal((await requests()).length, 0);
  assert.equal((await api(sys + "/news?inbox=1")).unread[agent] ?? 0, 0);
  console.log("PASS answers routed to correct work items, one approved execution, no rejected execution");
}
