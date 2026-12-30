// Run from a directory with playwright-core installed. Supply absolute paths
// in SERVER_BIN, CHROME_BIN and CORE_CMD. Set TRAY=1 for the bell reply path.
// A disposable Server and real Core call a loopback-only scripted model.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { createServer as http } from "node:http";
import { mkdtemp, rm, mkdir, writeFile } from "node:fs/promises";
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
const local = "apteva-models";
await mkdir(join(root, "integrations"));
await writeFile(
  join(root, "integrations", local + ".json"),
  JSON.stringify({
    slug: local,
    name: "Models",
    base_url: "{{base_url}}",
    auth: {
      types: ["api_key"],
      headers: { Authorization: "Bearer {{api_key}}" },
      credential_fields: [
        { name: "api_key", label: "Key" },
        { name: "base_url", label: "Address" },
      ],
    },
    tools: [
      {
        name: "list_models",
        description: "List models",
        method: "GET",
        path: "/models",
        input_schema: { type: "object", properties: {} },
      },
    ],
    runtime: { role: "llm", provider_key: local, env: { APTEVA_MODELS_API_KEY: "{{credentials.api_key}}" } },
  }),
);
let finalID,
  submitted = false,
  onMessage,
  asked = false,
  done = false;
const model = http(async (r, w) => {
  let raw = "";
  for await (const b of r) raw += b;
  w.setHeader("Content-Type", "application/json");
  if (r.url.endsWith("/models"))
    return w.end(JSON.stringify({ object: "list", data: [{ id: "scripted", object: "model" }] }));
  if (!r.url.endsWith("/chat/completions")) {
    w.statusCode = 404;
    return w.end("{}");
  }
  const input = JSON.parse(raw);
  const toolNames = input.tools?.map((t) => t.function?.name) ?? [];
  const helper = raw.includes("You are Apteva Helper");
  const user = JSON.stringify(input.messages.filter((x) => x.role !== "system"));
  let call;

  if (
    finalID &&
    !submitted &&
    toolNames.some((t) => t?.endsWith("system_work_update")) &&
    user.includes("Submit my memo")
  ) {
    submitted = true;
    call = {
      name: "apteva-system_system_work_update",
      arguments: JSON.stringify({ action: "finish", id: finalID, reason: "Tuesday final memo" }),
    };
  } else if (
    onMessage &&
    toolNames.some((x) => x?.endsWith("system_request")) &&
    user.includes("Draft my memo") &&
    !asked
  ) {
    const orig = await onMessage();

    asked = true;
    call = {
      name: "apteva-system_system_request",
      arguments: JSON.stringify({ key: "q1", parent_id: orig.id, to: "@owner", message: "Which day?" }),
    };
  } else if (onMessage && toolNames.length && user.includes("Use Tuesday") && !done) {
    const orig = await onMessage();
    done = true;
    call = {
      name: "apteva-system_system_reply",
      arguments: JSON.stringify({
        key: "r1",
        parent_id: orig.id,
        outcome: "completed",
        message: "Draft is ready Tuesday",
      }),
    };
  }
  const msg = {
    role: "assistant",
    content: helper
      ? JSON.stringify({
          answer: "Check this draft",
          name: "Planner",
          instructions: "Prepare memos and ask which day.",
        })
      : "Acknowledged",
  };
  if (call) {
    delete msg.content;
    msg.tool_calls = [{ index: 0, id: "call_" + randomUUID(), type: "function", function: call }];
  }
  const base = { id: "chat-" + randomUUID(), created: 1, model: "scripted" };
  const usage = { prompt_tokens: 400, completion_tokens: 20, total_tokens: 420 };
  const finish_reason = call ? "tool_calls" : "stop";
  if (!input.stream)
    return w.end(
      JSON.stringify({
        ...base,
        object: "chat.completion",
        choices: [{ index: 0, message: msg, finish_reason }],
        usage,
      }),
    );
  w.setHeader("Content-Type", "text/event-stream");
  for (const payload of [
    { choices: [{ index: 0, delta: msg, finish_reason: null }] },
    { choices: [{ index: 0, delta: {}, finish_reason }] },
    { choices: [], usage },
  ])
    w.write("data: " + JSON.stringify({ ...base, object: "chat.completion.chunk", ...payload }) + "\n\n");
  w.end("data: [DONE]\n\n");
}).listen(0, "127.0.0.1");
await once(model, "listening");
const modelURL = "http://127.0.0.1:" + model.address().port + "/v1";
let server, browser, page;
async function start() {
  server = spawn(process.env.SERVER_BIN, [], {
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
      HTTP_PROXY: "http://127.0.0.1:1",
      HTTPS_PROXY: "http://127.0.0.1:1",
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
  await start();
  browser = await chromium.launch({ executablePath: process.env.CHROME_BIN });
  page = await browser.newPage({ baseURL });
  page.setDefaultTimeout(30000);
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
  await api("/auth/onboarding/complete", { interface_level: "personal" });
  const system = "/projects/" + project + "/system";
  const button = (name) => page.getByRole("button", { name, exact: true });
  await page.goto("/conversations?project=" + project);
  await page.getByText("Create your first agent", { exact: true }).waitFor();
  await snap("01-empty", true);
  await api("/connections", {
    source: "local",
    app_slug: local,
    name: "Models",
    auth_type: "api_key",
    project_id: project,
    auto_mcp: false,
    credentials: { api_key: "test", base_url: modelURL },
  });
  await page.goto("/setup?project=" + project);
  await page.getByText("Configure with AI", { exact: true }).click();
  await page.getByLabel("What should your agent do?").fill("Create a memo planner");
  await button("Ask Helper").click();
  await page.getByText("Check this draft").waitFor();
  await button("Create and start agent").click();
  const chat = page.getByLabel("Message Planner", { exact: true });
  await chat.waitFor({ timeout: 18000 });
  console.log("Native Helper started agent");
  onMessage = async () => (await api(system + "/interactions")).interactions.find((x) => x.message === "Draft my memo");
  await snap("02-first", true);
  await button("New conversation").click();
  await page.getByLabel("Conversation title").fill("Weekly writing");
  await button("Save").click();
  await button("Weekly writing").waitFor();
  const url = page.url();
  assert.ok(url.includes("conversation=apteva-chat"));
  await chat.fill("Draft my memo");
  await page.goto("/inbox?project=" + project);
  await page.goBack();
  await chat.waitFor();
  assert.equal(await chat.inputValue(), "Draft my memo");
  console.log("draft restored");

  await button("Send message").click();
  await button("Track as work").waitFor();
  await page.getByText("Which day?", { exact: true }).waitFor();
  await snap("03-question", true);
  await button("Track as work").click();
  await page
    .getByRole("link", { name: /Open work/ })
    .first()
    .waitFor();
  await snap("04-tracked");
  const bell = page.getByRole("button", { name: /^Notifications/ });
  await bell.click();
  const tray = page.getByRole("region", { name: "Notifications" });
  await tray.getByText("Which day?", { exact: true }).waitFor();
  await snap("05-inbox", true);
  if (process.env.TRAY) {
    await tray.getByLabel("Your answer").fill("Use Tuesday");
    await tray.getByRole("button", { name: "Send answer" }).click();
    await tray.getByText("Which day?", { exact: true }).waitFor({ state: "hidden" });
    await bell.click();
  } else {
    await bell.click();
    await chat.fill("Use Tuesday");
    await chat.press("Enter");
  }
  await page.getByText("Draft is ready Tuesday", { exact: true }).first().waitFor({ timeout: 18000 });
  await snap("06-answer", true);
  assert.equal((await api(system + "/requests")).requests.length, 0);
  assert.equal((await api(system + "/interactions")).interactions.filter((x) => x.action === "receive").length, 1);
  console.log("Resolved original request via", process.env.TRAY ? "bell" : "composer");
  const tracked = (await api(system + "/work")).items.find((x) => x.source_id);
  console.log("Tracked work after answer and message reply", tracked.status);
  assert.equal(tracked.status, "open");
  finalID = tracked.id;
  await chat.fill("Submit my memo");
  await button("Send message").click();
  await page.goto("/inbox?project=" + project);
  await page.getByText("Draft my memo", { exact: true }).first().click({ timeout: 30000 });
  await page.getByText("Tuesday final memo", { exact: true }).first().waitFor();
  await snap("07-result");
  await page.getByRole("link", { name: "Open chat", exact: true }).first().click();
  const result = page.getByText("Tuesday final memo", { exact: true });
  await result.first().waitFor();
  await snap("08-return", true);
  assert.equal(await result.count(), 1);
  await chat.waitFor();
  assert.equal(await chat.inputValue(), "", "accepted message reappeared as a draft");
  assert.ok(page.url().includes("conversation=apteva-chat"));
  await button("Weekly writing").click();
  await button("Rename").click();
  await page.getByLabel("Conversation title").fill("Updated topic");
  await button("Save").click();
  await button("Updated topic").waitFor();
  await button("Updated topic").click();
  await button("Archive").click();
  await page.getByPlaceholder("Search conversations").waitFor({ state: "hidden" });
  await button("Updated topic").click();
  await button("General").click();
  await page.getByText("Write your first message to Planner.", { exact: true }).waitFor();
  assert.equal(await result.count(), 0);
  await button("General").click();
  await page.getByPlaceholder("Search conversations").fill("Tuesday");
  await page.getByRole("button", { name: /Updated topic.*Archived/ }).click();
  await result.waitFor();
  await button("Updated topic").click();
  await button("Restore").click();
  console.log("Isolated, renamed, archived, searched and restored named chat");

  assert.equal((await api(system + "/work?id=" + finalID)).items[0].status, "done");
  console.log("Left Chat during completion, found final result once on original Chat via Inbox");
  assert.deepEqual(await api("/apps?project_id=" + project), []);
  assert.deepEqual(await api("/apps?scope=global"), []);
  assert.deepEqual(errors, []);
  console.log("Native chat and work verified with zero apps");
} catch (error) {
  if (page)
    console.error(
      await page
        .locator("body")
        .innerText({ timeout: 1500 })
        .then(
          (s) => s.slice(-600),
          () => "No page",
        ),
    );
  throw error;
} finally {
  model.close();
  await browser?.close();
  await stop();
  await rm(root, { recursive: true, force: true });
}
