// Exercise the dashboard embedded in the binary using a new local database.
// Only Playwright Core and a local Chrome binary are required. No cloud keys.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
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
async function start() {
  server = spawn(process.env.SERVER_BIN, [], {
    cwd: root, stdio: "ignore",
    env: { PATH: process.env.PATH, HOME: root, APTEVA_HOME: root,
      DB_PATH: join(root, "test.db"), DATA_DIR: join(root, "data"),
      APTEVA_BIND: "127.0.0.1", PORT: port, APTEVA_REGISTRATION: "open",
      APTEVA_BOOT_META_AGENTS: "0", CORE_CMD: "/bin/false" }
  });
  for (let i = 0; i < 150; i++) {
    if (server.exitCode !== null) throw Error("Server exited during startup");
    if (await fetch(baseURL + "/api/auth/status").then(r => r.ok, () => false)) return;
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
  browser = await chromium.launch({executablePath: process.env.CHROME_BIN});
  page = await browser.newPage({baseURL});
  page.setDefaultTimeout(6000);
  const api = async (path, data) => {
    const response = await page.request.fetch("/api" + path, { method: data ? "POST" : "GET", data });
    assert.ok(response.ok(), path + " returned " + response.status());
    return response.json();
  };
  const credentials = { email: "operator@example.test", password: randomUUID() + "Ap1!" };
  await api("/auth/register", credentials);
  await api("/auth/login", credentials);
  const {project_id: project} = await api("/auth/onboarding/status");
  assert.ok(project);
  await api("/auth/onboarding/complete", {interface_level: "personal"});
  const system = "/projects/" + project + "/system";
  const button = name => page.getByRole("button", {name, exact:true});
  const pane = page.getByRole("region", {name:"Work details"});
  const openAction = async name => {
    await pane.getByRole("button", {name:"Actions",exact:true}).click();
    await page.getByRole("menuitem", {name, exact:true}).click();
    await page.getByRole("dialog", {name, exact:true}).waitFor();
  };
  const checkCanFinish = async () => {
    await openAction("Mark done");
    await button("Cancel").click();
  };
  const title = "Independent brief";
  const row = page.getByText(title, {exact:true}).first();
  await page.goto("/work?project=" + project);
  await button("New work").click();
  await page.getByLabel("Title", {exact:true}).fill(title);
  await page.getByLabel("Instructions", {exact:true}).fill("Read this brief.");
  await page.locator('input[type=file]').first().setInputFiles({
    name: "brief.txt", mimeType: "text/plain", buffer: Buffer.from("Budget = 25")
  });
  let lost = false;
  await page.route("**/system/work", async route => {
    if (!lost && route.request().method() === "POST") {
      const result = await route.fetch();
      assert.ok(result.ok(), "Save returned " + result.status());
      lost = true;
      return route.abort("failed");
    }
    await route.continue();
  });
  await button("Create work").click();
  await page.locator("form [role=alert]").waitFor();
  assert.ok(lost);
  await button("Create work").click();
  await button("Create work").waitFor({state:"hidden"});
  await pane.getByRole("heading", {name:title}).waitFor();
  await page.getByText("brief.txt", {exact:true}).first().waitFor();
  const work = (await api(system + "/work")).items;
  assert.equal(work.length, 1);
  assert.ok(!work[0].owner_id);
  assert.equal((await api(system + "/interactions")).interactions?.length || 0, 0);
  console.log("Created unassigned work with a file, retried once, no messages");
  await page.setViewportSize({width:375, height:760});
  await openAction("Edit work");
  const instructions = page.getByRole("textbox", {name:"Instructions", exact:true});
  assert.equal(await instructions.inputValue(), "Read this brief.");
  await instructions.fill("Summarize the attached budget.");
  assert.ok(await page.getByRole("dialog").evaluate(el => el.scrollWidth <= el.clientWidth));
  await button("Save").click();
  await page.getByText("Summarize the attached budget.", {exact:true}).waitFor();
  await page.reload();
  await pane.getByRole("heading", {name:title}).waitFor();
  await page.getByText("Summarize the attached budget.", {exact:true}).waitFor();
  await page.getByText("Edited", {exact:true}).waitFor();
  await button("Back to work").click();
  const search = page.getByLabel("Search work");
  await search.fill("unknown assignment");
  await page.getByText("No matching work.",{exact:true}).waitFor();
  await search.fill("attached budget");
  await page.getByRole("region",{name:"Ongoing"}).getByText(title,{exact:true}).click();
  await pane.getByRole("heading",{name:title}).waitFor();
  assert.equal(new URL(page.url()).searchParams.get("item"),work[0].id);
  await page.getByText("brief.txt", {exact:true}).first().waitFor();
  assert.equal((await api(system + "/interactions")).interactions?.length || 0, 0);
  await page.setViewportSize({width:1280, height:720});
  await openAction("Mark done");
  await page.getByLabel("Result", {exact:true}).fill("Ready to read");
  await button("Mark done").click();
  await pane.getByText("Ready to read", {exact:true}).first().waitFor();
  await page.getByRole("region",{name:"Completed"}).getByText(title,{exact:true}).waitFor();
  assert.equal(new URL(page.url()).searchParams.get("item"),work[0].id);
  await page.goto("/inbox?project=" + project);
  await page.getByText("You’re all caught up.", {exact:true}).waitFor();
  assert.equal(await row.count(), 0);
  // Use the item permalink to check the same work after the restart.
  await page.goto("/work?project=" + project + "&item=" + work[0].id);
  await page.getByText("Ready to read", {exact:true}).first().waitFor();
  await openAction("Reopen");
  await page.getByLabel("Reason to reopen").fill("One more pass");
  await button("Reopen").click();
  await page.getByRole("dialog").waitFor({state:"hidden"});
  await pane.getByText("Result", {exact:true}).waitFor({state:"hidden"});
  await checkCanFinish();
  await stop();
  await start();
  await page.reload();
  await checkCanFinish();
  assert.equal((await api(system + "/work")).items[0].id, work[0].id);
  console.log("Confirmed an empty Inbox, opened the result in Work, reopened the work and restarted Server");
  const stopped = await api("/agents", {
    name: "Writer", directive: "Write reports.", project_id: project, start: false,
    mode: "cautious", include_channels: false, bound_app_install_ids: []
  });
  const runtime = await api(system + "/runtime");
  const agent = Object.keys(runtime.agent_ids).find(k => runtime.agent_ids[k] === stopped.id);
  assert.ok(agent);
  const input = await api(system + "/interactions?agent_id=" + stopped.id, {
    action: "receive", agent, key: "memo", message: "Prepare a memo",
    uploads: [{filename:"memo.txt", mimeType:"text/plain", data:Buffer.from("Sales").toString("base64")}]
  });
  await page.goto("/conversations?project=" + project + "&agent=" + stopped.id);
  await page.getByText("Prepare a memo",{exact:true}).first().waitFor();
  assert.equal(await button("Track as work").count(), 0);
  // Chat keeps work controls out of the conversation. Link the existing
  // message through the same work API as the dashboard agent widget.
  const item = await api(system + "/work", {action:"create", key:"track-memo", source_id:input.id, title:""});
  assert.ok(item.id);
  await page.goto("/work?project=" + project + "&item=" + item.id);
  await checkCanFinish();
  await page.getByText("memo.txt", {exact:true}).first().waitFor();
  const tracked = (await api(system + "/work")).items.find(x => x.source_id === input.id);
  assert.equal(tracked.owner_id, stopped.id);
  await page.getByRole("link",{name:"Open chat",exact:true}).first().click();
  await page.getByText("Prepare a memo",{exact:true}).first().waitFor();
  assert.equal(await page.getByRole("link", {name:/Open work/}).count(), 0);
  assert.equal((await api(system + "/interactions")).interactions.length, 1);
  await page.goto("/work?project=" + project + "&item=" + work[0].id);
  await openAction("Assign");
  await page.getByLabel("Assign to").selectOption(agent);
  await button("Assign").click();
  // Direct work never creates a chat, even after assignment to an agent.
  await page.getByRole("button", {name: /^Independent brief.*Writer/}).waitFor();
  assert.equal(await page.getByRole("link", {name:"Open chat",exact:true}).count(), 0);
  const assigned = (await api(system + "/work?id=" + work[0].id)).items[0];
  assert.equal(assigned.owner_id, stopped.id);
  assert.equal(assigned.instructions, "Summarize the attached budget.");
  assert.equal(assigned.files[0].filename, "brief.txt");
  assert.ok(assigned.events.some(event => event.note === "Ready to read"));
  assert.deepEqual(await api("/apps?project_id=" + project), []);
  assert.deepEqual(await api("/apps?scope=global"), []);
  console.log("Tracked a message without resending it, assigned the original brief later and verified zero apps");
} catch (error) {
  if (page) console.error(await page.locator("body").innerText({timeout:1500}).then(s=>s.slice(-600),()=>"No page"));
  throw error;
} finally {
  await browser?.close();
  await stop();
  await rm(root,{recursive:true,force:true});
}
