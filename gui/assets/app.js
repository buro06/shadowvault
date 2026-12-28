import { Call, Clipboard } from "/wails/runtime.js";

const backend = (name, ...args) => Call.ByName("main.Backend." + name, ...args);
const service = (method, params = null) => backend("Call", method, params);

const $ = (id) => document.getElementById(id);
const main = $("main");
const dialog = $("dialog");

// ---- Small helpers -------------------------------------------------------

// h builds an element. Text is never parsed as HTML: names of files and jobs
// may contain anything.
function h(tag, props, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v === undefined || v === null || (v === false && k !== "spellcheck")) continue;
    if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else if (k === "class") e.className = v;
    else if (k in e && k !== "list" && k !== "for") e[k] = v;
    else e.setAttribute(k, v === true ? "" : v);
  }
  e.append(...children.flat(Infinity).filter((c) => c !== null && c !== undefined && c !== false));
  return e;
}

const message = (err) => String(err?.message || err);

function size(n) {
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  for (; n >= 1024 && i < units.length - 1; i++) n /= 1024;
  return `${n.toLocaleString(undefined, { maximumFractionDigits: i && n < 100 ? 1 : 0 })} ${units[i]}`;
}

// Go sends its zero time for "never".
const time = (text) => (text && !text.startsWith("0001") ? new Date(text) : null);

const clock = (date) => date.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" });

function when(date) {
  if (!date) return "never";
  const day = (d) => new Date(d.getFullYear(), d.getMonth(), d.getDate());
  const days = Math.round((day(date) - day(new Date())) / 864e5);
  if (days === 0) return `today at ${clock(date)}`;
  if (days === -1) return `yesterday at ${clock(date)}`;
  if (days === 1) return `tomorrow at ${clock(date)}`;
  return `${date.toLocaleDateString(undefined, { weekday: "short", day: "numeric", month: "short", year: "numeric" })} at ${clock(date)}`;
}

const count = (n, one, many = one + "s") => `${n.toLocaleString()} ${n === 1 ? one : many}`;

function toast(text) {
  $("toast").textContent = text;
  $("toast").classList.add("on");
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => $("toast").classList.remove("on"), 3500);
}

// act runs something for a button: it cannot be pressed twice, and a failure is
// shown in the error box.
async function act(button, errorBox, work) {
  button.disabled = true;
  if (errorBox) errorBox.textContent = "";
  try {
    return await work();
  } catch (err) {
    if (errorBox) errorBox.textContent = message(err);
    else toast(message(err));
  } finally {
    button.disabled = false;
  }
}

function openDialog(title, build) {
  const error = h("div", { class: "error", role: "alert" });
  const form = h("form", { method: "dialog", onsubmit: (e) => e.preventDefault() });
  form.append(h("h2", {}, title), ...build(error, () => dialog.close()));
  dialog.replaceChildren(form);
  dialog.showModal();
}

function confirmDialog(title, text, action, work) {
  openDialog(title, (error, close) => [
    h("p", {}, text),
    error,
    h("div", { class: "row end" },
      h("button", { type: "button", onclick: close, autofocus: true }, "Cancel"),
      h("button", { type: "button", class: "primary", id: "confirm", onclick: (e) => act(e.target, error, async () => { await work(); close(); await refresh(); }) }, action)),
  ]);
}

const field = (label, input) => h("label", { class: "field" }, h("span", {}, label), input);

// ---- Status --------------------------------------------------------------

let page = "backups";
let status = null; // control.Status, or null while the service is not running
let state = "";    // of the service
let shown = "";    // what the current page was drawn from

async function refresh() {
  try {
    state = await backend("ServiceState");
    status = state === "running" ? await service("status") : null;
  } catch (err) {
    status = null;
    state = message(err);
  }
  draw();
  if ($("usage")) loadUsage();
}

async function poll() {
  if (document.visibilityState === "visible") await refresh();
  setTimeout(poll, 1000);
}

let pressed = false;
addEventListener("pointerdown", () => { pressed = true; }, true);
for (const e of ["pointerup", "pointercancel", "blur"]) addEventListener(e, () => setTimeout(() => { pressed = false; }), true);

// draw redraws the page if anything it shows has changed, keeping the focus.
function draw(force = false) {
  const view = !status ? "service" : !status.destination ? "setup" : page;
  // Pages that the user is typing in are not redrawn by status changes.
  const live = { service: state, setup: "", backups: status, restore: status?.restore, settings: status?.destination }[view];
  const key = view + JSON.stringify(live ?? "") + (view === "backups" ? new Date().toDateString() : "");
  if (key === shown && !force) return;

  const same = shown.startsWith(view);
  // Replacing a button while it is pressed would lose the click, and replacing
  // a field what is typed in it. The next poll draws instead.
  const typing = main.contains(document.activeElement) && document.activeElement.matches("input");
  if (same && !force && (pressed || typing)) return;
  const focus = same ? document.activeElement?.id : "";
  shown = key;
  for (const b of $("nav").querySelectorAll("button")) {
    b.disabled = view === "service" || view === "setup";
    if (b.dataset.page === view) b.setAttribute("aria-current", "page"); else b.removeAttribute("aria-current");
  }
  if (same && view === "restore" && !force) {
    drawRestoreStatus();
    return;
  }
  const top = same ? main.scrollTop : 0;
  main.replaceChildren(...{ service: serviceView, setup: setupView, backups: backupsView, restore: restoreView, settings: settingsView }[view]());
  main.scrollTop = top;
  if (focus) $(focus)?.focus();
}

$("nav").addEventListener("click", (e) => {
  if (!e.target.dataset.page) return;
  page = e.target.dataset.page;
  if (page === "restore") place = null;
  draw(true);
});

// ---- Service not running -------------------------------------------------

function serviceView() {
  const missing = state === "missing";
  const known = missing || state === "stopped";
  const error = h("div", { class: "error", role: "alert" }, known ? "" : state);
  return [
    h("div", { class: "head" }, h("h2", {}, missing ? "Welcome to ShadowVault" : "The backup service is not running")),
    h("div", { class: "panel" },
      h("p", {}, missing
        ? "Backups are made by a Windows service, so that they run even when nobody is signed in. It needs to be installed once."
        : "No backups are made until it runs again."),
      error,
      h("button", { class: "primary", id: "start-service", onclick: (e) => act(e.target, error, async () => { await backend("StartService"); await refresh(); }) },
        missing ? "Install the service" : "Start the service")),
  ];
}

// ---- Setup ---------------------------------------------------------------

function setupView() {
  const saved = { host: "", port: 22, user: "", path: "", keyFile: "" };
  const box = h("div");
  serverStep(box, saved);
  return [h("div", { class: "head" }, h("h2", {}, "Where should backups go?")), box];
}

function serverStep(box, d) {
  const error = h("div", { class: "error", role: "alert" });
  const input = (id, value, extra) => h("input", { id, value, spellcheck: false, autocomplete: "off", ...extra });
  const host = input("host", d.host, { placeholder: "nas.example.com", required: true });
  const port = input("port", d.port, { type: "number", min: 1, max: 65535, required: true });
  const user = input("user", d.user, { required: true });
  const path = input("path", d.path, { placeholder: "/backups/this-pc", required: true, pattern: "/.*", title: "The full path, starting with /" });
  const key = input("key", d.keyFile, { required: true, placeholder: "Choose a key, or create one" });
  const made = h("div");

  const create = h("button", { type: "button", id: "create-key", onclick: (e) => act(e.target, error, async () => {
    const k = await service("create-key");
    key.value = k.file;
    made.replaceChildren(
      h("p", {}, "Add this line to the file .ssh/authorized_keys of the user on the server, or paste it where the NAS asks for the user's SSH public key:"),
      h("p", {}, h("code", { id: "public-key" }, k.public)),
      h("p", {}, h("button", { type: "button", onclick: async () => { await Clipboard.SetText(k.public); toast("Copied"); } }, "Copy")));
  }) }, "Create a key");

  const form = h("form", { class: "panel", onsubmit: (e) => {
    e.preventDefault();
    act(next, error, async () => {
      Object.assign(d, { host: host.value.trim(), port: Number(port.value), user: user.value.trim(), path: path.value.trim(), keyFile: key.value.trim() });
      const keys = await service("scan-host", { host: d.host, port: d.port });
      hostStep(box, d, keys);
    });
  } });
  const next = h("button", { class: "primary", id: "next" }, "Next");
  form.append(
    h("p", { class: "muted" }, "ShadowVault stores backups on a server you can reach over SSH (SFTP), such as a NAS. They are encrypted before they leave this computer."),
    h("div", { class: "two" }, field("Server", host), field("Port", port)),
    field("User name", user),
    field("Folder on the server", path),
    field("SSH private key", key),
    h("div", { class: "row" },
      h("button", { type: "button", onclick: (e) => act(e.target, error, async () => { key.value = (await backend("PickFile", "Choose an SSH private key")) || key.value; }) }, "Choose a file"),
      create),
    made, error,
    h("div", { class: "row end" }, next));
  box.replaceChildren(form);
}

function hostStep(box, d, keys) {
  box.replaceChildren(h("div", { class: "panel" },
    h("h3", {}, `Is this really ${d.host}?`),
    h("p", {}, "Compare these fingerprints with the ones the server shows for its own SSH keys. If they differ, someone may be posing as your server."),
    h("table", {}, h("tbody", {}, keys.map((k) => h("tr", {}, h("td", { class: "kind" }, k.key.split(" ")[0]), h("td", { class: "name" }, h("code", {}, k.fingerprint)))))),
    h("div", { class: "row end" },
      h("button", { onclick: () => serverStep(box, d) }, "Back"),
      h("button", { class: "primary", id: "trust", onclick: () => { d.hostKeys = keys.map((k) => k.key); passwordStep(box, d); } }, "They match"))));
}

function passwordStep(box, d) {
  const error = h("div", { class: "error", role: "alert" });
  const radio = (id, label, checked) => h("label", { class: "check" }, h("input", { type: "radio", name: "kind", id, checked, onchange: () => update() }), label);
  const password = h("input", { type: "password", id: "password", required: true, autocomplete: "new-password" });
  const again = h("input", { type: "password", id: "again", autocomplete: "new-password" });
  const noted = h("input", { type: "checkbox", id: "noted" });
  const fresh = h("div", {}, field("Repeat the password", again),
    h("p", {}, "Without this password nobody can restore your backups, and it cannot be reset. If this computer is lost, a copy stored only on it is lost too."),
    h("label", { class: "check" }, noted, "I have saved the password somewhere other than this computer."));
  const done = h("button", { class: "primary", id: "finish" }, "Finish");

  const form = h("form", { class: "panel", onsubmit: (e) => {
    e.preventDefault();
    act(done, error, async () => {
      const create = $("new").checked;
      if (create && password.value !== again.value) throw new Error("The passwords do not match.");
      await service("setup", { destination: d, password: password.value, create });
      toast("Connected");
      await refresh();
    });
  } },
    h("fieldset", {}, h("legend", {}, "The folder on the server"),
      radio("new", "is for a new backup repository", true),
      radio("existing", "already holds a ShadowVault repository")),
    field("Repository password", password), fresh, error,
    h("div", { class: "row end" }, h("button", { type: "button", onclick: () => serverStep(box, d) }, "Back"), done));
  box.replaceChildren(form);

  function update() {
    const create = $("new").checked;
    fresh.hidden = !create;
    again.required = noted.required = create;
  }
  update();
}

// ---- Backups -------------------------------------------------------------

const dayNames = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];

function scheduleText(s) {
  if (s.everyHours === 1) return "Every hour";
  if (s.everyHours) return `Every ${s.everyHours} hours`;
  if (!s.at) return "Only when started by hand";
  const at = clock(new Date(`2000-01-01T${s.at}`));
  if (!s.days?.length) return `Every day at ${at}`;
  return `${s.days.map((d) => dayNames[d].slice(0, 3)).join(", ")} at ${at}`;
}

function backupsView() {
  const jobs = status.jobs;
  return [
    h("div", { class: "head" }, h("h2", {}, "Backups"), h("button", { class: "primary", id: "add-job", onclick: () => editJob() }, "Add a backup")),
    !status.hasPassword && passwordNeeded(),
    status.pruneError && h("div", { class: "error" }, "Old snapshots could not be removed: " + status.pruneError),
    jobs.length ? jobs.map(jobCard) : h("div", { class: "panel" }, h("h3", {}, "Nothing is backed up yet"), h("p", {}, "Add a backup to choose folders and how often to save them.")),
    h("section", { class: "panel", id: "usage" }, usageLines()),
  ].flat().filter(Boolean);
}

// Measuring takes the service a while, so it is done after backups and otherwise
// only now and then.
let usage = { server: "", key: "", until: 0, busy: false, data: null, error: "" };

async function loadUsage() {
  const server = JSON.stringify(status.destination);
  const key = JSON.stringify([server, status.lastPrune, status.jobs.map((j) => j.state.lastEnd)]);
  if (usage.busy || (key === usage.key && Date.now() < usage.until)) return;
  const mine = usage = { server, key, until: 0, busy: true, data: server === usage.server ? usage.data : null, error: "" };
  try {
    mine.data = await service("usage");
    mine.until = Date.now() + 10 * 60e3;
  } catch (err) {
    mine.error = message(err);
    mine.until = Date.now() + 60e3;
  }
  mine.busy = false;
  // By now the user may have gone to another page or server.
  if (JSON.stringify(status?.destination) === server) $("usage")?.replaceChildren(...usageLines());
}

function usageLines() {
  const u = usage.server === JSON.stringify(status.destination) ? usage.data : null;
  return [
    h("h3", {}, "Backup server"),
    u && u.total > 0 && h("progress", { max: u.total, value: u.total - u.free, "aria-label": "Space used on the server" }),
    u && h("div", {}, `Backups take up ${size(u.stored)}` + (u.total > 0 ? `, ${size(u.free)} free of ${size(u.total)}` : "")),
    u?.low && h("div", { class: "warn" }, "The server is nearly full. Free some space there, or keep fewer snapshots under Settings."),
    usage.error ? h("div", { class: "warn" }, "The space on the server could not be checked: " + usage.error) : !u && h("div", { class: "muted" }, "Measuring…"),
  ].filter(Boolean);
}

function passwordNeeded() {
  const error = h("div", { class: "error", role: "alert" });
  const input = h("input", { type: "password", id: "missing-password", required: true });
  const button = h("button", { class: "primary" }, "Save");
  return h("form", { class: "panel", onsubmit: (e) => { e.preventDefault(); act(button, error, async () => { await service("set-password", input.value); await refresh(); }); } },
    h("h3", { class: "bad" }, "The service needs the repository password"),
    field("Repository password", input), error, button);
}

function jobCard(j) {
  const running = status.running?.jobId === j.id ? status.running : null;
  const s = j.state;
  const next = time(j.next);
  const lines = [];

  if (running) {
    const p = running.progress;
    lines.push(h("progress", { "aria-label": "Backup in progress" }),
      h("div", {}, running.activity.charAt(0).toUpperCase() + running.activity.slice(1)),
      p.bytes > 0 && h("div", { class: "muted" }, `${p.files ? count(p.files, "file") + ", " : ""}${size(p.bytes)} read, ${size(p.uploaded)} uploaded`));
  } else {
    if (s.error === "cancelled") lines.push(h("div", { class: "warn" }, `Cancelled ${when(time(s.lastEnd))}`));
    else if (s.error) lines.push(h("div", { class: "error" }, `Failed ${when(time(s.lastEnd))}: ${s.error}`));
    const last = time(s.lastSuccess);
    lines.push(h("div", { class: last && !s.error ? "good" : "" }, last ? `Last backup ${when(last)}` : "Not backed up yet"));
    if (s.skipped && !s.error) lines.push(h("div", { class: "warn" }, `${count(s.skipped, "item")} could not be read. Restore shows which.`));
    if (next) lines.push(h("div", { class: "muted" }, next < new Date() ? "Next backup soon" : `Next backup ${when(next)}`));
  }

  return h("section", { class: "panel" }, h("div", { class: "split" },
    h("div", {}, h("h3", {}, j.name), h("div", { class: "muted" }, scheduleText(j.schedule)),
      h("div", { class: "muted path" }, j.paths.join("  ·  "))),
    h("div", { class: "row" },
      running
        ? h("button", { id: "cancel-" + j.id, onclick: (e) => act(e.target, null, () => service("cancel")) }, "Cancel")
        : h("button", { id: "run-" + j.id, onclick: (e) => act(e.target, null, async () => { await service("run-job", j.id); if (status.running) toast("It starts when the running backup is done"); await refresh(); }) }, "Back up now"),
      h("button", { id: "edit-" + j.id, onclick: () => editJob(j) }, "Edit"))),
    lines);
}

// Stands for the whole disk in a job's list of paths.
const systemImage = "System image";
const experimental = "This is experimental: starting a computer from a restored image has not been tested yet. Keep another backup of anything important.";

function editJob(job) {
  const paths = [...(job?.paths || [])];
  const s = job?.schedule || { at: "02:00" };
  const kind = s.everyHours ? "hours" : !s.at ? "hand" : s.days?.length ? "week" : "day";

  openDialog(job ? "Edit backup" : "Add a backup", (error, close) => {
    const name = h("input", { id: "job-name", value: job?.name || "", required: true, maxLength: 80 });
    const list = h("ul", { class: "plain paths" });
    const system = h("button", { type: "button", id: "add-system", onclick: () => { paths.push(systemImage); if (!name.value) name.value = systemImage; drawPaths(); } }, "Add the whole system");
    const warning = h("p", { class: "warn" }, `A system image holds everything on the disk that Windows starts from. ${experimental}`);
    const drawPaths = () => {
      list.replaceChildren(...paths.map((p, i) => h("li", {}, h("span", { class: "path" }, p),
        h("button", { type: "button", class: "link", "aria-label": `Remove ${p}`, onclick: () => { paths.splice(i, 1); drawPaths(); } }, "Remove"))));
      system.disabled = paths.includes(systemImage);
      warning.hidden = !system.disabled;
    };
    const pick = (method, title) => async (e) => act(e.target, error, async () => {
      const p = await backend(method, title);
      if (p && !paths.some((q) => q.toLowerCase() === p.toLowerCase())) paths.push(p);
      if (!name.value && p) name.value = p.split("\\").filter(Boolean).pop();
      drawPaths();
    });
    drawPaths();

    const option = (value, text, selected) => h("option", { value, selected }, text);
    const how = h("select", { id: "job-kind", onchange: () => update() },
      option("day", "Every day", kind === "day"), option("week", "On some days of the week", kind === "week"),
      option("hours", "Every few hours", kind === "hours"), option("hand", "Only when I start it", kind === "hand"));
    const at = h("input", { type: "time", id: "job-at", value: s.at || "02:00", required: true });
    const hours = h("select", { id: "job-hours" }, [1, 2, 3, 4, 6, 8, 12].map((n) => option(n, n === 1 ? "Every hour" : `Every ${n} hours`, n === (s.everyHours || 4))));
    const days = [1, 2, 3, 4, 5, 6, 0].map((d) => h("input", { type: "checkbox", value: d, checked: s.days?.includes(d) }));
    const atField = field("Time", at), hoursField = field("How often", hours);
    const daysField = h("fieldset", {}, h("legend", {}, "Days"), h("div", { class: "row" }, days.map((d) => h("label", { class: "check" }, d, dayNames[d.value].slice(0, 3)))));
    function update() {
      atField.hidden = how.value !== "day" && how.value !== "week";
      at.required = !atField.hidden;
      daysField.hidden = how.value !== "week";
      hoursField.hidden = how.value !== "hours";
    }
    update();

    const save = h("button", { class: "primary", id: "save-job", onclick: (e) => {
      if (!e.target.form.reportValidity()) return;
      act(e.target, error, async () => {
        if (!paths.length) throw new Error("Add at least one folder or file.");
        const schedule = {};
        if (how.value === "hours") schedule.everyHours = Number(hours.value);
        if (how.value === "day" || how.value === "week") schedule.at = at.value;
        if (how.value === "week") {
          schedule.days = days.filter((d) => d.checked).map((d) => Number(d.value)).sort();
          if (!schedule.days.length) throw new Error("Choose at least one day.");
        }
        await service("save-job", { id: job?.id || "", name: name.value.trim(), paths, schedule });
        close();
        await refresh();
      });
    } }, "Save");

    return [
      h("fieldset", {}, h("legend", {}, "What to back up"), list,
        h("div", { class: "row" },
          h("button", { type: "button", id: "add-folder", onclick: pick("PickFolder", "Choose a folder or drive to back up") }, "Add a folder"),
          h("button", { type: "button", onclick: pick("PickFile", "Choose a file to back up") }, "Add a file"), system), warning),
      field("Name", name),
      field("When", how), daysField, atField, hoursField,
      h("p", { class: "muted" }, "If the computer is off at that time, the backup runs shortly after it is back on."),
      error,
      h("div", { class: "row end" },
        job && h("button", { type: "button", class: "bad", id: "delete-job", onclick: () => confirmDialog("Delete this backup?", `${job.name} will no longer run. What it has already saved stays and can still be restored, until old snapshots are removed.`, "Delete", () => service("delete-job", job.id)) }, "Delete"),
        h("button", { type: "button", onclick: close }, "Cancel"), save),
    ];
  });
}

// ---- Restore -------------------------------------------------------------

let place = null; // { snap, path: [...] } while looking into a snapshot
let chosen = "";  // the source whose snapshots are listed

function restoreView() {
  const head = h("div", { class: "head" }, h("h2", {}, "Restore"));
  const box = h("div", {}, h("p", { class: "muted" }, "Loading…"));
  (place ? browse : listSnapshots)(box).catch((err) => box.replaceChildren(h("div", { class: "error" }, message(err)),
    h("button", { onclick: () => draw(true) }, "Try again")));
  const at = h("div", { id: "restore-status" });
  queueMicrotask(drawRestoreStatus);
  return [head, at, box];
}

const sourceKey = (s) => s.host + "\n" + s.source;

async function listSnapshots(box) {
  const all = (await service("snapshots")).reverse();
  if (!all.length) {
    box.replaceChildren(h("div", { class: "panel" }, h("p", {}, "There is nothing to restore yet.")));
    return;
  }
  const hosts = new Set(all.map((s) => s.host));
  const sources = [...new Map(all.map((s) => [sourceKey(s), s])).values()].sort((a, b) => sourceKey(a).localeCompare(sourceKey(b)));
  if (!sources.some((s) => sourceKey(s) === chosen)) chosen = sourceKey(all[0]);

  const table = h("div", { class: "panel" });
  const select = h("select", { id: "source", onchange: () => { chosen = select.value; show(); } },
    sources.map((s) => h("option", { value: sourceKey(s), selected: sourceKey(s) === chosen }, hosts.size > 1 ? `${s.source} (${s.host})` : s.source)));
  const show = () => table.replaceChildren(h("table", {},
    h("thead", {}, h("tr", {}, h("th", {}, "Saved"), h("th", { class: "num" }, "Files"), h("th", { class: "num" }, "Size"))),
    h("tbody", {}, all.filter((s) => sourceKey(s) === chosen).map((s) => h("tr", {},
      h("td", { class: "name" }, h("button", { class: "link snapshot", onclick: () => { place = { snap: s, path: [] }; draw(true); } }, when(time(s.start))),
        s.problemCount > 0 && h("div", {}, h("button", { class: "link", onclick: () => problems(s) }, `${count(s.problemCount, "item")} could not be saved`)),
        s.notes?.map((n) => h("div", { class: "muted" }, n))),
      h("td", { class: "num" }, s.image ? "" : s.files.toLocaleString()), h("td", { class: "num" }, size(s.bytes)))))));
  show();
  box.replaceChildren(field("Backed-up item", select), table);
}

function problemList(list, total) {
  return h("div", { class: "scroll select" }, h("ul", { class: "plain" }, list.map((p) => h("li", { class: "path" }, p.path, h("div", { class: "muted" }, p.error)))),
    total > list.length && h("p", { class: "muted" }, `and ${(total - list.length).toLocaleString()} more`));
}

function problems(s) {
  openDialog("Not in this snapshot", (_, close) => [problemList(s.problems || [], s.problemCount),
    h("div", { class: "row end" }, h("button", { type: "button", onclick: close }, "Close"))]);
}

async function browse(box) {
  const { snap, path } = place;
  const items = await service("browse", { snapshot: snap.id, path: path.join("\\") });
  if (place?.snap !== snap || place.path !== path) return; // the user moved on
  const go = (p) => () => { place = { snap, path: p }; draw(true); };
  const crumbs = h("div", { class: "crumbs" },
    h("button", { class: "link", onclick: () => { place = null; draw(true); } }, "All snapshots"),
    h("span", {}, "›"), h("button", { class: "link", onclick: go([]) }, `${snap.source}, ${when(time(snap.start))}`),
    path.map((p, i) => [h("span", {}, "›"), h("button", { class: "link", onclick: go(path.slice(0, i + 1)) }, p)]));

  box.replaceChildren(crumbs, h("div", { class: "panel" },
    h("div", { class: "row" }, h("button", { class: "primary", id: "restore-all", onclick: () => snap.image && !path.length ? imageDialog(snap) : restoreDialog(snap, path) },
      path.length ? "Restore this folder" : snap.image ? "Restore the whole disk" : "Restore everything")),
    snap.image && !path.length && h("p", { class: "muted" }, "Or open a drive to restore single files and folders. Only what they need is downloaded."),
    items.length ? h("table", {},
      h("thead", {}, h("tr", {}, h("th", {}, "Name"), h("th", {}, "Changed"), h("th", { class: "num" }, "Size"), h("th"))),
      h("tbody", {}, items.slice(0, 2000).map((i) => h("tr", {},
        h("td", { class: "name path" }, i.folder ? h("button", { class: "link folder", onclick: go([...path, i.name]) }, i.name + "\\") : i.name),
        h("td", { class: "num" }, i.folder ? "" : new Date(i.modified).toLocaleDateString()),
        h("td", { class: "num" }, snap.image && i.folder && path.length ? "" : size(i.size)),
        h("td", { class: "act" }, h("button", { class: "link", "aria-label": `Restore ${i.name}`, onclick: () => restoreDialog(snap, snapIsFile(snap, items, i) ? [] : [...path, i.name]) }, "Restore"))))))
      : h("p", { class: "muted" }, "This folder is empty."),
    items.length > 2000 && h("p", { class: "muted" }, `Showing the first 2,000 of ${items.length.toLocaleString()} items.`)));
}

// A snapshot of a single file lists that file, whose path in it is empty.
const snapIsFile = (snap, items, i) => items.length === 1 && !i.folder && snap.source.endsWith("\\" + i.name) && snap.files === 1 && !place.path.length;

function restoreDialog(snap, path) {
  const what = path.length ? path.at(-1) : snap.source;
  const stamp = new Date(snap.start);
  const two = (n) => String(n).padStart(2, "0");
  const folder = `Restored ${stamp.getFullYear()}-${two(stamp.getMonth() + 1)}-${two(stamp.getDate())} ${two(stamp.getHours())}-${two(stamp.getMinutes())}`;

  openDialog("Restore", (error, close) => {
    const target = h("input", { id: "target", required: true, spellcheck: false, placeholder: "Choose where to put it" });
    return [
      h("p", { class: "path" }, what, h("span", { class: "muted" }, `, as saved ${when(stamp)}`)),
      field("Into this new folder", target),
      h("button", { type: "button", onclick: (e) => act(e.target, error, async () => {
        const p = await backend("PickFolder", "Choose where to put the restored files");
        if (p) target.value = p.replace(/\\$/, "") + "\\" + folder;
      }) }, "Choose a location"),
      h("p", { class: "muted" }, "Existing files are never overwritten: the folder must be new or empty."),
      error,
      h("div", { class: "row end" }, h("button", { type: "button", onclick: close }, "Cancel"),
        h("button", { class: "primary", id: "start-restore", onclick: (e) => {
          if (!e.target.form.reportValidity()) return;
          act(e.target, error, async () => { await service("restore", { snapshot: snap.id, path: path.join("\\"), target: target.value.trim() }); close(); await refresh(); });
        } }, "Restore")),
    ];
  });
}

function imageDialog(snap) {
  openDialog("Restore a system image", (error, close) => {
    const target = h("input", { id: "target", required: true, spellcheck: false, placeholder: "Choose where to put it" });
    const two = (n) => String(n).padStart(2, "0");
    const d = new Date(snap.start);
    return [
      h("p", {}, `This writes the disk of ${snap.host}, as saved ${when(d)}, to a new virtual disk file. Double-click that file in Windows to open the disk. It needs about ${size(snap.bytes * 1.1)} of free space.`),
      h("p", { class: "warn" }, experimental),
      field("Into this new file", target),
      h("button", { type: "button", onclick: (e) => act(e.target, error, async () => {
        target.value = (await backend("PickNewFile", `${snap.host} ${d.getFullYear()}-${two(d.getMonth() + 1)}-${two(d.getDate())}.vhdx`)) || target.value;
      }) }, "Choose a location"),
      error,
      h("div", { class: "row end" }, h("button", { type: "button", onclick: close }, "Cancel"),
        h("button", { class: "primary", id: "start-restore", onclick: (e) => {
          if (!e.target.form.reportValidity()) return;
          act(e.target, error, async () => { await service("restore", { snapshot: snap.id, path: "", target: target.value.trim() }); close(); await refresh(); });
        } }, "Restore")),
    ];
  });
}

let dismissed = "";

function drawRestoreStatus() {
  const at = $("restore-status"), r = status?.restore;
  if (!at) return;
  if (!r || r.started === dismissed) { at.replaceChildren(); return; }
  const p = r.progress;
  const target = r.request.target;
  const done = p.files ? `${count(p.files, "file")}, ${size(p.bytes)}` : size(p.bytes);

  at.replaceChildren(h("div", { class: "panel" }, h("div", { class: "split" }, h("div", {},
    h("h3", { class: r.running ? "" : r.error ? "bad" : "good" }, r.running ? "Restoring" : r.error ? "The restore did not finish" : "Restored"),
    h("div", { class: "muted path" }, target),
    r.running && h("progress", { max: Math.max(p.totalBytes, 1), value: p.bytes, "aria-label": "Restore progress" }),
    r.running ? h("div", { class: "muted" }, p.totalBytes ? `${done} of ${size(p.totalBytes)}` : "Opening the repository") : !r.error && h("div", {}, done),
    r.error && h("div", { class: "error" }, r.error),
    r.problemCount > 0 && [h("div", { class: "warn" }, `${count(r.problemCount, "item was", "items were")} not restored, or without all permissions or attributes:`), problemList(r.problems, r.problemCount)]),
    h("div", { class: "row" },
      r.running ? h("button", { id: "cancel-restore", onclick: (e) => act(e.target, null, () => service("cancel-restore")) }, "Cancel") : [
        !r.error && h("button", { id: "open-target", onclick: (e) => act(e.target, null, () => backend("OpenFolder", target)) }, "Open folder"),
        h("button", { onclick: () => { dismissed = r.started; drawRestoreStatus(); } }, "Dismiss")]))));
}

// ---- Settings ------------------------------------------------------------

function recoveryDialog() {
  openDialog("Save a recovery file", (error, close) => {
    const password = h("input", { id: "recovery-password", type: "password", required: true, autocomplete: "off" });
    return [
      h("p", {}, "Type the repository password. The file is encrypted with it, and you need both the file and the password for a recovery."),
      field("Repository password", password),
      error,
      h("div", { class: "row end" }, h("button", { type: "button", onclick: close }, "Cancel"),
        h("button", { class: "primary", id: "save-recovery", onclick: (e) => {
          if (!e.target.form.reportValidity()) return;
          act(e.target, error, async () => {
            const path = await backend("SaveRecoveryFile", password.value);
            if (path) { close(); toast("Saved " + path); }
          });
        } }, "Save")),
    ];
  });
}

function settingsView() {
  const d = status.destination;
  const keep = h("div", {}, h("p", { class: "muted" }, "Loading…"));
  loadRetention(keep).catch((err) => keep.replaceChildren(h("div", { class: "error" }, message(err)), h("button", { onclick: () => draw(true) }, "Try again")));
  const auto = h("input", { type: "checkbox", id: "autostart", disabled: true, onchange: (e) => act(e.target, null, async () => {
    try { await backend("SetAutostart", auto.checked); } catch (err) { auto.checked = !auto.checked; throw err; }
  }) });
  backend("Autostart").then((on) => { auto.checked = on; auto.disabled = false; }, (err) => toast(message(err)));

  return [
    h("div", { class: "head" }, h("h2", {}, "Settings")),
    h("section", { class: "panel" }, h("h3", {}, "How many snapshots to keep"),
      h("p", { class: "muted" }, "A snapshot is kept if any of these rules wants it: for example, 7 daily keeps the last one of each of the 7 most recent days with a backup. The others are removed about once a day, after a backup."), keep),
    h("section", { class: "panel" }, h("h3", {}, "Backup server"),
      h("p", { class: "select path" }, `${d.user}@${d.host}${d.port === 22 ? "" : ":" + d.port}, folder ${d.path}`),
      h("button", { id: "disconnect", onclick: () => confirmDialog("Use a different server?",
        "This computer forgets the current repository and its password. The backups on the server stay, and you can connect to them again with the password. No backups are made until you connect to a repository.",
        "Disconnect", () => service("disconnect")) }, "Use a different server")),
    h("section", { class: "panel" }, h("h3", {}, "Recovery file"),
      h("p", { class: "muted" }, "If this computer breaks down, the ShadowVault recovery program uses this file to reach your backups. It holds the server's details and the SSH key, encrypted with the repository password. Keep it on a USB stick or another computer, not only on this one."),
      h("button", { id: "recovery-file", onclick: recoveryDialog }, "Save a recovery file")),
    h("section", { class: "panel" }, h("h3", {}, "Tray icon"),
      h("label", { class: "check" }, auto, "Show it when I sign in to Windows, to warn me about failed backups")),
  ];
}

async function loadRetention(box) {
  const r = await service("retention");
  const error = h("div", { class: "error", role: "alert" });
  const inputs = [["last", "Most recent"], ["hourly", "Hourly"], ["daily", "Daily"], ["weekly", "Weekly"], ["monthly", "Monthly"], ["yearly", "Yearly"]]
    .map(([k, label]) => [k, label, h("input", { type: "number", id: "keep-" + k, min: 0, max: 9999, value: r[k], required: true })]);
  const save = h("button", { class: "primary", id: "save-retention" }, "Save");
  box.replaceChildren(h("form", { onsubmit: (e) => {
    e.preventDefault();
    act(save, error, async () => {
      await service("set-retention", Object.fromEntries(inputs.map(([k, , i]) => [k, Number(i.value)])));
      toast("Saved");
    });
  } }, h("div", { class: "grid" }, inputs.map(([, label, i]) => field(label, i))), error, save));
}

poll();
