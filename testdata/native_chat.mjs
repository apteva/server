// Run from a directory with playwright-core installed. Supply absolute paths
// in SERVER_BIN, CHROME_BIN and CORE_CMD. Set TRAY=1 for the bell reply path.
// Set INTERRUPTIONS=reject or approve for the final reliability checks. Include chat_interruptions.mjs.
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
let flowModel, lookups = 0;
let finalID,
  submitted = false,
  onMessage,
  asked = false,
  done = false;
const resetInputs = new Map();
let resetProbe = "";
let draftAnswer, discovery=false, created=false, reported=false;
let skipAsked=false, draftSent=false, contactAsked=false, contactSaved=false;
const model = http(async (r, w) => {
  let raw = "";
  for await (const b of r) raw += b;
  w.setHeader("Content-Type", "application/json");
  if (flowModel && r.url.split("?")[0].endsWith("/forecast")) {
    lookups++;
    return w.end(JSON.stringify({ temperature: 16 }));
  }
  if (r.url.endsWith("/models"))
    return w.end(JSON.stringify({ object: "list", data: [{ id: "scripted", object: "model" }] }));
  if (!r.url.endsWith("/chat/completions")) {
    w.statusCode = 404;
    return w.end("{}");
  }
  const input = JSON.parse(raw);
  const toolNames = input.tools?.map((t) => t.function?.name) ?? [];

  const user = JSON.stringify(input.messages.filter((x) => x.role !== "system"));
  let call;

  if (flowModel) {
    call = await flowModel(user, toolNames);
  } else if (resetProbe && user.includes(resetProbe) && !resetInputs.has(resetProbe) && toolNames.includes("apteva-system_system_reply")) {
    const orig = await onMessage();
    resetInputs.set(resetProbe, JSON.stringify(input.messages));
    call={name:"apteva-system_system_reply",arguments:JSON.stringify({
      key:"reply-"+orig.id,parent_id:orig.id,message:"Saved "+resetProbe
    })};
  } else if (onMessage && user.includes("Ask about the draft") && !skipAsked && toolNames.includes("apteva-system_system_request")) {
    skipAsked=true;
    const orig=await onMessage();
    call={name:"apteva-system_system_request",arguments:JSON.stringify({
      key:"draft-check",parent_id:orig.id,to:"@owner",message:"Did you see the draft?",choices:["Yes, I see it","Try again"]
    })};
  } else if (onMessage && user.includes("Review a contact") && !contactAsked && toolNames.includes("apteva-system_system_request")) {
    contactAsked=true;
    const orig=await onMessage();
    call={name:"apteva-system_system_request", arguments:JSON.stringify({
      key:"contact",parent_id:orig.id,to:"@owner",message:"Check the contact details",
      data:{card:{type:"proposal",title:"Contact proposal",fields:[{key:"email",type:"email",label:"Contact email",required:true}],
        actions:[{id:"save",label:"Save contact"},{id:"decline",label:"Decline"}]}}
    })};
  } else if (contactAsked && !contactSaved && user.includes("anna@example.test") && toolNames.includes("apteva-system_system_reply")) {
    contactSaved=true;
    call={name:"apteva-system_system_reply",arguments:JSON.stringify({key:"contact-reply",parent_id:(await onMessage()).id,message:"Received the contact details"})};
  } else if (!draftSent && onMessage && user.includes("day and write messages") && toolNames.includes("apteva-system_system_request")) {
    draftSent=true;
    const orig=await onMessage();
    call={name:"apteva-system_system_request",arguments:JSON.stringify({
      key:"planner",to:"@owner",parent_id:orig.id,
      data:{card:{type:"proposal",title:"Review your agent",fields:[
        {key:"name",type:"text",label:"Agent name",value:"Day planner",required:true},
        {key:"instructions",type:"textarea",label:"Instructions",value:"Plan my day and draft short messages.",required:true}
      ],actions:[{id:"create_agent",label:"Create and start agent"}]}},
      message:"Here’s an assistant for planning your day and drafting messages."
    })};
  } else if (!discovery && draftAnswer && user.includes("The operator confirmed the reviewed values") && !toolNames.includes("apteva-server_agents_create") && toolNames.includes("search_tools")) {
    discovery=true;
    call={name:"search_tools",arguments:JSON.stringify({query:"apteva-server_agents_create"})};
  } else if (!created && draftAnswer && user.includes("The operator confirmed the reviewed values")) {
    const reply=await draftAnswer();
    assert.ok(reply?.parent_id);
    assert.ok(toolNames.includes("apteva-server_agents_create"),toolNames.join(","));
    created=true;
    call={name:"apteva-server_agents_create",arguments:JSON.stringify({name:reply.data.values.name,idempotency_key:reply.parent_id})};
  } else if (created && !reported && user.includes("The operator confirmed the reviewed values")) {
    reported=true;
    call={name:"apteva-system_system_reply",arguments:JSON.stringify({key:"planner-ready",parent_id:(await onMessage()).id,message:"Planner is ready."})};
  } else if (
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
    content:"Acknowledged",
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
  if (call?.name === "apteva-system_system_reply" && call.arguments.includes(" Tuesday")) {
    const split = call.arguments.indexOf(" Tuesday");
    assert.ok(split > 0);
    const first = structuredClone(msg);
    first.tool_calls[0].function.arguments = call.arguments.slice(0, split);
    const chunk = { ...base, object:"chat.completion.chunk", choices:[{ index:0, delta:first, finish_reason:null }] };
    w.write("data: "+JSON.stringify(chunk)+"\n\n");
    await delay(2500);
    msg.tool_calls = [{index:0, function:{arguments:call.arguments.slice(split)}}];
    delete msg.role;
  }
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
if (process.env.INTERRUPTIONS) {
  await writeFile(join(root,"integrations/openmeteo-weather.json"), JSON.stringify({
    slug:"openmeteo-weather", name:"OpenMeteo", base_url:modelURL, auth:{types:["none"]},
    tools:[{name:"get_current_weather", description:"Check weather", method:"GET", path:"/forecast",
      input_schema:{type:"object",properties:{latitude:{type:"number"},longitude:{type:"number"},timezone:{type:"string"}}}}],
  }));
}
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
async function run() {
  await start();
  browser = await chromium.launch({ executablePath: process.env.CHROME_BIN });
  const context = await browser.newContext({ baseURL });
  page = await context.newPage();
  page.setDefaultTimeout(14000);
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
  if (process.env.TRAY || process.env.INTERRUPTIONS) {
    await page.goto("/");
    await button("Skip for now").click();
    await page.getByRole("link", { name: "Connect your AI" }).waitFor();
    assert.equal(new URL(page.url()).pathname, "/conversations");
    assert.equal((await api("/agents?project_id=" + project))?.length ?? 0, 0);
    console.log("Skipping provider opened Chat without creating agents");
  }
  await api("/connections", {
    source: "local",
    app_slug: local,
    name: "Models",
    auth_type: "api_key",
    project_id: project,
    auto_mcp: false,
    credentials: { api_key: "test", base_url: modelURL },
  });
  if (process.env.INTERRUPTIONS) {
    const { scriptedPlanner, runFlow, setupPlanner } = await import("./chat_interruptions.mjs");
    flowModel = scriptedPlanner(api, system);
    const agent = await setupPlanner(page, api, project);
    const approve = process.env.INTERRUPTIONS === "approve";
    await runFlow(page, api, project, agent, approve);
    assert.equal(lookups, approve ? 1 : 0);
    assert.deepEqual(errors, []);
    return;
  }
  // Existing sessions on the removed chooser should also land in native Chat.
  await page.goto(process.env.TRAY ? "/" : "/onboarding/setup");
  const goal = page.getByRole("textbox", { name: "Message Apteva Helper" });
  await goal.waitFor();
  assert.equal(new URL(page.url()).pathname, "/conversations");
  await snap("01-empty", true);
  const intent="Help me create an agent to plan my day and write messages. Keep it short and ask me if anything’s unclear.";
  assert.equal((await api("/agents?project_id="+project))?.length ?? 0,0);
  onMessage=async()=> (await api(system+"/interactions")).interactions.find(x=>x.message===intent);
  await page.getByRole("heading",{name:"How can I help?"}).waitFor();
  assert.equal(await goal.inputValue(),"");
  assert.equal(await button("Create an agent").count(),0);
  const navigation = page.getByRole("navigation", { name: "Main navigation" });
  assert.equal(await navigation.getByRole("link", { name: "New agent", exact: true }).getAttribute("href"), "/agents/new");
  assert.equal(await navigation.locator("a[data-tour]").first().getAttribute("href"), "/dashboard");
  assert.equal(await navigation.locator('a[aria-current="page"]').first().getAttribute("href"), "/conversations");
  assert.equal(await page.getByRole("main").getByRole("link",{name:/^(New agent|Manage)$/i}).count(),0);
  assert.equal(await button("New conversation").count(),1);
  const composer = goal.locator("xpath=ancestor::form");
  assert.equal(await button("Refresh").count(),0);
  const add = composer.getByRole("button", {name:"Add to message"});
  const attach = composer.getByRole("menuitem", {name:"Attach files"});
  const border = () => composer.evaluate(el=>getComputedStyle(el).borderTopColor);
  await goal.evaluate(el=>el.blur());
  const neutral = await border();
  await add.click();
  await attach.waitFor();
  assert.equal(await border(),neutral);
  assert.equal(await composer.getByRole("menuitem").count(),1);
  await page.keyboard.press("Escape");
  assert.equal(await add.getAttribute("aria-expanded"),"false");
  assert.equal(await add.evaluate(el=>el===document.activeElement),true);
  await page.keyboard.press("ArrowDown");
  await attach.waitFor();
  await goal.click();
  await attach.waitFor({state:"hidden"});
  await add.click();
  const chooser = page.waitForEvent("filechooser");
  await attach.click();
  await (await chooser).setFiles({name:"notes.txt",mimeType:"text/plain",buffer:Buffer.from("A test note")});
  assert.equal(await border(),neutral);
  await attach.waitFor({state:"hidden"});
  await button("Remove notes.txt").click();
  await goal.evaluate(el=>{
    for(const mode of ["paste","drop"]) {
      const transfer=new DataTransfer();
      transfer.items.add(new File(["test"],mode+".txt",{type:"text/plain"}));
      el.dispatchEvent(mode==="paste" ? new ClipboardEvent(mode,{clipboardData:transfer,bubbles:true}) : new DragEvent(mode,{dataTransfer:transfer,bubbles:true}));
    }
  });
  await button("Remove paste.txt").click();
  await button("Remove drop.txt").click();
  // A second idle tab has no pending turn to poll. It must see the reply through live updates.
  const second=await page.context().newPage();
  await second.goto(page.url());
  await second.getByRole("heading",{name:"How can I help?"}).waitFor();
  await goal.fill(intent);
  await goal.press("Enter");
  await button("Create and start agent").waitFor();
  await second.getByRole("button",{name:"Create and start agent"}).waitFor({timeout:8000});
  const inbox = "/inbox?project=" + encodeURIComponent(project);
  const getDrafts = async () => {
    const r=await api(system+"/requests?attention=1");
    return [...(r.requests??[]),...(r.proposals??[])].filter(x=>x.data?.card?.actions?.[0]?.id==="create_agent");
  };
  draftAnswer=async()=> (await api(system+"/interactions")).interactions.find(x=>x.action==="reply" && x.data?.action==="create_agent");
  const [draft] = await getDrafts();
  assert.ok(draft?.id);
  assert.equal(draft.action,"request");
  assert.equal(draft.data.card.actions[0].operation,undefined);
  assert.equal(draft.data.agent_draft,undefined);
  await page.getByLabel("Agent name", {exact:true}).fill("Planner revised");
  await button("Dismiss").click();
  await button("Create and start agent").waitFor({state:"hidden"});
  await second.getByRole("button",{name:"Create and start agent"}).waitFor({state:"hidden",timeout:8000});
  assert.equal(await button("Reopen").count(),0);
  assert.equal(await page.getByText(/Draft dismissed/).count(),0);
  assert.equal((await getDrafts())[0].data.review.status,"dismissed");
  await second.goto(inbox);
  await second.getByRole("button",{name:"History",exact:true}).click();
  await second.getByRole("button",{name:"Reopen"}).click();
  await page.getByRole("button",{name:"Create and start agent"}).waitFor({timeout:8000});
  assert.equal(await page.getByLabel("Agent name",{exact:true}).inputValue(),"Planner revised");
  await page.reload();
  await button("Create and start agent").waitFor();
  const notifications = page.getByRole("button",{name:/^Notifications/});
  await notifications.click();
  const panel = page.getByRole("region",{name:"Notifications"});
  await panel.getByRole("button",{name:"Review your agent"}).click();
  await page.getByRole("dialog").getByRole("button",{name:"Dismiss",exact:true}).click();
  await panel.getByText("Planner revised",{exact:true}).waitFor({state:"hidden"});
  await notifications.click();
  await button("Create and start agent").waitFor({state:"hidden",timeout:8000});
  assert.equal(await button("Reopen").count(),0);
  await second.getByRole("button",{name:"Reopen"}).click();
  await button("Create and start agent").waitFor();
  await page.getByLabel("Agent name",{exact:true}).fill("Planner");
  await second.close();
  console.log("Edited, dismissed and reopened one draft across Chat, Inbox, bell and reload");
  console.log("Idle tab received live reply, file picker, drop and paste passed");
  assert.equal((await api("/agents?project_id="+project))?.length ?? 0,0);
  await snap("01-review", true);
  await button("Create and start agent").click();
  await page.getByRole("link",{name:/Chat with Planner/}).click();
  const chat = page.getByLabel("Message Planner", { exact: true });
  await chat.waitFor({ timeout: 18000 });
  assert.equal((await getDrafts()).length,0);
  assert.equal((await api("/agents?project_id="+project)).filter(a=>a.name==="Planner").length,1);
  const feedback=(await api(system+"/interactions")).interactions.filter(x=>x.action==="notice" && x.parent_id===draft.id).reverse();
  assert.deepEqual(feedback.map(x=>x.data.event),["dismissed","reopened","dismissed","reopened"]);
  assert.ok(feedback.every(x=>x.recipient_id===draft.sender_id && x.conversation===draft.conversation && !x.decision));
  const answer=await draftAnswer();
  assert.equal(answer.parent_id,draft.id);
  assert.equal(answer.data.values.name,"Planner");
  assert.ok(created && reported);
  console.log("Native Helper started agent with one lifecycle message per review");
  onMessage = async () => (await api(system + "/interactions")).interactions.find((x) => x.message === "Draft my memo");
  await snap("02-first", true);
  await button("New conversation").click();
  await button("Planner").click();
  const general = owner => button("General").filter({hasText:owner});
  const rowBounds = name => button(name).evaluate(el => {
    const rect = el.parentElement.getBoundingClientRect();
    return [rect.top,rect.width,rect.height];
  });
  const beforeMenu = await rowBounds("Untitled");
  assert.ok(beforeMenu[1]>260);
  await button("Options for Untitled").click();
  await button("Rename").waitFor();
  assert.deepEqual(await rowBounds("Untitled"),beforeMenu);
  await page.keyboard.press("Escape");
  await button("Rename").waitFor({state:"hidden"});
  await page.setViewportSize({width:390,height:844});
  await button("Conversations").click();
  const mobileBounds = await rowBounds("Untitled");
  await button("Options for Untitled").click();
  await button("Rename").waitFor();
  assert.deepEqual(await rowBounds("Untitled"),mobileBounds);
  if (process.env.SHOTS) await page.screenshot({path:join(process.env.SHOTS,"conversation-menu-mobile.png")});
  await page.keyboard.press("Escape");
  await button("Rename").waitFor({state:"hidden"});
  await page.getByRole("dialog",{name:"Conversations"}).getByRole("button",{name:"Close"}).click();
  await page.setViewportSize({width:1360,height:852});
  await button("Options for Untitled").click();
  await button("Rename").click();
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

  await page.getByText("Which day?", { exact: true }).waitFor();
  const sidebar = page.getByRole("navigation",{name:"Conversations"});
  await sidebar.getByRole("button",{name:"Needs your answer"}).waitFor({timeout:8000});
  await button("Weekly writing").getByText("Planner",{exact:true}).waitFor();
  await button("Weekly writing").locator("time[datetime]").waitFor();
  await button("Options for Weekly writing").click();
  const card = await rowBounds("Weekly writing");
  const floating = await button("Rename").boundingBox();
  assert.ok(floating.y >= card[0]+card[2], "Menu obscures the active conversation");
  if (process.env.SHOTS) await page.screenshot({path:join(process.env.SHOTS,"conversation-menu.png")});
  await page.keyboard.press("Escape");
  await snap("03-question", true);
  assert.equal(await button("Track as work").count(),0);
  // Link the message independently so this scenario still verifies Work and Chat lifecycles.
  const source = (await api(system+"/interactions")).interactions.find(x=>x.message==="Draft my memo");
  await api(system+"/work",{action:"create",key:"track-"+source.id,source_id:source.id,title:""});
  assert.equal(await page.getByRole("link",{name:/Open work/}).count(),0);
  const bell = page.getByRole("button", { name: /^Notifications/ });
  await bell.click();
  const tray = page.getByRole("region", { name: "Notifications" });
  await tray.getByText("Which day?", { exact: true }).waitFor();
  await snap("05-inbox", true);
  if (process.env.TRAY) {
    await tray.getByText("Which day?",{exact:true}).click();
    await tray.getByLabel("Your answer").fill("Use Tuesday");
    await tray.getByRole("button", { name: "Send answer" }).click();
    await tray.getByText("Which day?", { exact: true }).waitFor({ state: "hidden" });
    await bell.click();
  } else {
    await bell.click();
    await chat.fill("Use Tuesday");
    await chat.press("Enter");
  }
  // The one-line preview should be in the same position as the saved reply,
  // even when an owner answer separates it from the original message.
  const preview = page.locator("[data-streaming]").filter({hasText:"Draft is ready"});
  await preview.waitFor({timeout:18000});
  const previewBox = await preview.boundingBox();
  const finalReply=page.locator(".chat-md:not([data-streaming])").filter({hasText:"Draft is ready Tuesday"});
  await finalReply.waitFor({timeout:18000});
  assert.equal(await page.locator("[data-streaming]").count(),0);
  assert.equal(await finalReply.count(),1);
  const savedBox = await finalReply.boundingBox();
  assert.ok(Math.abs(previewBox.y - savedBox.y) <= 1, `Reply jumped from ${previewBox.y} to ${savedBox.y}`);
  await sidebar.getByRole("button",{name:"Needs your answer"}).waitFor({state:"hidden",timeout:8000});
  console.log("Stable desktop and mobile menus, agent, date and attention badge verified");
  console.log("Live preview replaced once by saved reply");
  await snap("06-answer", true);
  assert.equal((await api(system + "/requests")).requests.length, 0);
  const received = (await api(system + "/interactions")).interactions.filter((x) => x.action === "receive");
  assert.equal(received.filter(x=>x.message===intent).length,1);
  assert.equal(received.filter(x=>x.message!==intent).length,1);
  console.log("Resolved original request via", process.env.TRAY ? "bell" : "composer");
  const tracked = (await api(system + "/work")).items.find((x) => x.source_id);
  console.log("Tracked work after answer and message reply", tracked.status);
  assert.equal(tracked.status, "open");
  finalID = tracked.id;
  await chat.fill("Submit my memo");
  await button("Send message").click();
  await page.goto("/inbox?project=" + project);
  await page.getByText("You’re all caught up.",{exact:true}).waitFor();
  assert.equal(await page.getByText("Draft my memo",{exact:true}).count(),0);
  await page.goto("/work?project="+project);
  await button("All").click();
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
  await button("Options for Weekly writing").click();
  await button("Rename").click();
  await page.getByLabel("Conversation title").fill("Updated topic");
  await button("Save").click();
  await button("Options for Updated topic").click();
  await button("Archive").click();
  await page.getByText("Write your first message to Planner.", { exact: true }).waitFor();
  assert.equal(await result.count(), 0);
  await page.getByPlaceholder("Search conversations").fill("Tuesday");
  await page.getByRole("button", {name: /^Updated topic.*Archived/}).click();
  await result.waitFor();
  await button("Archived").click();
  await button("Options for Updated topic").click();
  await button("Restore").click();
  await button("Archived").waitFor();
  await page.setViewportSize({width:390,height:844});
  await button("Conversations").click();
  await general("Planner").click();
  await page.getByText("Write your first message to Planner.",{exact:true}).waitFor();
  await button("Conversations").click();
  await button("Updated topic").click();
  await result.waitFor();
  await page.setViewportSize({width:1360,height:852});
  console.log("Isolated, renamed, archived, searched and restored named chat");

  assert.equal((await api(system + "/work?id=" + finalID)).items[0].status, "done");
  console.log("Left Chat during completion, found final result once on original Chat via Work");
  assert.deepEqual(await api("/apps?project_id=" + project), []);
  assert.deepEqual(await api("/apps?scope=global"), []);
  await page.goto("/dashboard");
  await button("Add widget").first().waitFor();
  await page.getByRole("heading", { name: "Dashboard", level: 1, exact: true }).waitFor();
  assert.match(await page.title(), /Dashboard/);
  const dashboardHeader = page.locator("header").filter({ has: button("Add widget") });
  assert.doesNotMatch(await dashboardHeader.innerText(), /What needs attention|\d+ errors?\b/i);
  await page.goto("/");
  await goal.waitFor();
  await page.getByRole("link",{name:/Chat with Planner/}).waitFor();
  assert.equal(await button("Create and start agent").count(),0);
  assert.equal(new URL(page.url()).pathname, "/conversations");
  console.log("Dashboard stays accessible and Home returns to native Chat");
  onMessage=async()=> (await api(system+"/interactions")).interactions.find(x=>x.message==="Review a contact");
  await goal.fill("Review a contact");
  await goal.press("Enter");
  await page.getByLabel("Contact email").waitFor({timeout:18000});
  assert.equal(await button("Save contact").isDisabled(),true);
  assert.equal(await button("Approve").count(),0);
  const layout=await page.request.patch("/api/ui-layout/projects/"+encodeURIComponent(project)+"/surfaces/dashboard.home",{
    data:{value:[{id:"inbox",component:"native:inbox",size:"half"}]}
  });
  assert.ok(layout.ok(), "could not add the Inbox widget: "+layout.status());
  const widget=await page.context().newPage();
  await widget.goto("/dashboard");
  const widgetRow=widget.getByRole("button",{name:/Contact proposal/});
  await widgetRow.waitFor({timeout:12000});
  assert.equal(await widgetRow.count(),1);
  if(process.env.SHOTS)await widget.screenshot({path:join(process.env.SHOTS,"inbox-widget.png")});
  const review = await page.context().newPage();
  await review.goto(inbox);
  const reviewRow=review.getByRole("button",{name:/Contact proposal/});
  await reviewRow.waitFor();
  assert.equal(await reviewRow.count(),1);
  assert.equal(await review.getByRole("button",{name:"Save contact"}).count(),0);
  assert.equal(await review.getByRole("navigation",{name:"Inbox"}).getByText("Updates",{exact:true}).count(),0);
  assert.equal(await review.getByText(/helper:[0-9]+/).count(),0);
  if(process.env.SHOTS)await review.screenshot({path:join(process.env.SHOTS,"inbox-page.png")});
  await reviewRow.click();
  await review.getByRole("button",{name:"Save contact"}).waitFor();
  assert.equal(await review.getByRole("button",{name:"Save contact"}).count(),1);
  const [contact] = (await api(system+"/requests")).requests;
  if (process.env.TRAY) {
    await notifications.click();
    await panel.getByRole("button",{name:"Contact proposal"}).click();
    await page.getByRole("dialog").getByLabel("Contact email").fill("anna@example.test");
    await page.getByRole("dialog").getByRole("button",{name:"Save contact"}).click();
    await panel.getByText("Contact proposal").waitFor({state:"hidden"});
    await notifications.click();
  } else {
    await review.getByLabel("Contact email").fill("anna@example.test");
    await review.getByRole("button",{name:"Save contact"}).click();
  }
  await review.getByRole("button",{name:"Save contact"}).waitFor({state:"hidden",timeout:10000});
  await widgetRow.waitFor({state:"hidden",timeout:10000});
  await widget.close();
  await review.close();
  await page.getByText("Received the contact details",{exact:true}).waitFor({timeout:18000});
  assert.equal(await button("Save contact").count(),0);
  const responses=(await api(system+"/interactions")).interactions.filter(x=>x.parent_id===contact.id && x.action==="reply");
  assert.equal(responses.length,1);
  assert.equal(responses[0].data.values.email,"anna@example.test");
  assert.equal(responses[0].choice,"save");
  assert.equal(responses[0].decision,undefined);
  console.log("One structured response delivered to the original conversation without an approval");
  onMessage=async()=> (await api(system+"/interactions")).interactions.find(x=>x.message==="Ask about the draft");
  await goal.fill("Ask about the draft");
  await goal.press("Enter");
  await button("Yes, I see it").waitFor({timeout:18000});
  const [skip]=(await api(system+"/requests")).requests;
  assert.ok(skip?.id);
  await button("Dismiss").click();
  await button("Yes, I see it").waitFor({state:"hidden"});
  await page.reload();
  await goal.waitFor();
  await page.getByText("Ask about the draft",{exact:true}).waitFor();
  assert.equal(await page.getByText(/Did you see the draft|This question is closed/).count(),0);
  assert.equal((await api(system+"/requests")).requests.length,0);
  assert.equal((await api(system+"/interactions")).interactions.some(x=>x.parent_id===skip.id && x.action==="reply"),false);
  assert.equal((await api(system+"/interactions")).interactions.filter(x=>x.parent_id===skip.id && x.action==="notice" && x.data.event==="dismissed").length,1);
  console.log("Dismissed a question with a notice and no answer or leftover card after reload");
  // Inspect the actual model payloads produced by Core. An empty transcript
  // on screen is insufficient evidence of isolation or a successful reset.
  if (process.env.TRAY) {
    await page.goto(url);
    await chat.waitFor();
    await result.waitFor();
    await button("Options for Updated topic").click();
    await button("Clear").click();
    await button("Clear conversation").click();
    await result.waitFor({state:"hidden"});
    assert.equal((await api(system+"/work?id="+finalID)).items[0].status,"done");
    await general("Planner").click();
    await page.getByText("Write your first message to Planner.",{exact:true}).waitFor();
    await page.locator('button[aria-label="General"][aria-current="page"]').waitFor();
  }
  const input = process.env.TRAY ? chat : goal;
  const owner = process.env.TRAY ? "Planner" : "Apteva Helper";
  const options = general(owner).locator("..").getByRole("button", {name:"Options for General"});
  const say = async text => {
    resetProbe=text;
    onMessage=async()=> (await api(system+"/interactions")).interactions.find(x=>x.message===text);
    await input.fill(text);
    await input.press("Enter");
    await page.getByText("Saved "+text,{exact:true}).waitFor({timeout:20000});
    resetProbe="";
    return resetInputs.get(text);
  };
  const secret="orchid-"+randomUUID();
  const control="meadow-"+randomUUID();
  await say(secret);
  await button("New conversation").click();
  await button(owner).click();
  await button("Options for Untitled").click();
  await button("Rename").click();
  await page.getByLabel("Conversation title").fill("Side notes");
  await button("Save").click();
  await button("Side notes").waitFor();
  assert.ok(!(await say(control)).includes(secret));
  await general(owner).click();
  await page.getByText("Saved "+secret,{exact:true}).waitFor();
  await options.click();
  await button("Clear").click();
  await button("Cancel").click();
  await page.getByText("Saved "+secret,{exact:true}).waitFor();
  const observer=await page.context().newPage();
  await observer.goto(page.url());
  await observer.getByText("Saved "+secret,{exact:true}).waitFor();
  await options.click();
  await button("Clear").click();
  await button("Clear conversation").click();
  await page.getByText("Saved "+secret,{exact:true}).waitFor({state:"hidden"});
  await page.waitForURL(/conversation=apteva-chat/);
  const clearedURL=page.url();
  await observer.getByText("Saved "+secret,{exact:true}).waitFor({state:"hidden",timeout:10000});
  await observer.close();
  await page.reload();
  await input.waitFor();
  await general(owner).waitFor();
  const clean=await say("fresh-"+randomUUID());
  assert.ok(!clean.includes(secret) && !clean.includes(control),"Cleared thread included previous model context");
  await button("Side notes").click();
  await page.getByText("Saved "+control,{exact:true}).waitFor();
  const kept=await say("followup-"+randomUUID());
  assert.ok(kept.includes(control) && !kept.includes(secret),"Other chat lost or inherited context");
  await button("Options for Side notes").click();
  await button("Delete").click();
  await button("Delete conversation").click();
  await button("Side notes").waitFor({state:"hidden"});
  await page.goto(clearedURL);
  await input.waitFor();
  await general(owner).waitFor();
  assert.equal(await button("Side notes").count(),0);
  assert.equal((await api(system + "/work?id=" + finalID)).items[0].status,"done");
  console.log("Confirmed context reset, adjacent thread continuity and deletion for",process.env.TRAY?"Planner":"Helper");
  assert.deepEqual(errors, []);
  console.log("Native chat and work verified with zero apps");
}
try {
  await run();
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
