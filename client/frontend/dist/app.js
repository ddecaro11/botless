// Botless desktop UI. Calls Go methods of RecorderService through the Wails
// runtime and redraws on the "state" event.
import { Call, Events } from "/wails/runtime.js";

const svc = (method, ...args) => Call.ByName(`main.RecorderService.${method}`, ...args);
const $ = (id) => document.getElementById(id);
const show = (el, on) => el.classList.toggle("hidden", !on);

const PLATFORMS = {
  zoom: "Zoom", google_meet: "Google Meet", teams: "Microsoft Teams", webex: "Webex",
  slack: "Slack", in_person: "in presenza", other: "",
};
const PENDING = { finalizing: "Invio audio…", processing: "Elaborazione…", ready: "Pronto", failed: "Non riuscita" };
const MEETING = { recording: "In registrazione", processing: "In elaborazione", ready: "Pronto", failed: "Non riuscita" };

let state = null;
let currentSummary = null;

function toast(msg) {
  const t = $("toast");
  t.textContent = msg;
  show(t, true);
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => show(t, false), 4000);
}

async function run(fn) {
  try { return await fn(); } catch (e) { toast(e?.message || String(e)); }
}

function fmtDuration(ms) {
  const s = Math.floor(ms / 1000);
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), sec = s % 60;
  const mm = String(m).padStart(2, "0"), ss = String(sec).padStart(2, "0");
  return h > 0 ? `${h}:${mm}:${ss}` : `${mm}:${ss}`;
}

function fmtDate(iso) {
  return new Date(iso).toLocaleString("it-IT", { day: "2-digit", month: "short", hour: "2-digit", minute: "2-digit" });
}

function li(text, badgeText, badgeClass) {
  const item = document.createElement("li");
  const label = document.createElement("span");
  label.textContent = text;
  item.append(label);
  if (badgeText) {
    const b = document.createElement("span");
    b.className = `badge ${badgeClass || ""}`;
    b.textContent = badgeText;
    item.append(b);
  }
  return item;
}

// ---- rendering ----

function render(st) {
  state = st;
  const inSummary = !$("view-summary").classList.contains("hidden");
  show($("view-login"), !st.signed_in);
  show($("view-home"), st.signed_in && !inSummary);
  show($("account"), st.signed_in);
  $("user-email").textContent = st.user?.email || "";

  const rec = st.recorder;
  const active = rec.state === "recording" || rec.state === "paused";
  show($("idle"), !active);
  show($("recording"), active);
  if (active) {
    $("timer").textContent = fmtDuration(rec.elapsed_ms);
    $("rec-title").textContent = rec.title;
    $("rec-state").textContent = rec.state === "paused" ? "In pausa" : "Registrazione";
    $("rec-dot").classList.toggle("paused", rec.state === "paused");
    $("pause").textContent = rec.state === "paused" ? "Riprendi" : "Pausa";
  }

  show($("detected"), !!st.detected_call && !active);
  if (st.detected_call) {
    const { platform, app } = st.detected_call;
    const name = PLATFORMS[platform];
    $("detected-text").textContent =
      name ? `Call ${name} rilevata` : app ? `Call rilevata in ${app}` : "Call rilevata";
  }

  const pending = $("pending");
  pending.replaceChildren();
  for (const m of st.pending) {
    const item = li(m.title, PENDING[m.state] || m.state, m.state);
    if (m.state === "failed") {
      item.title = m.error || "";
      const rm = document.createElement("button");
      rm.className = "link small";
      rm.textContent = "Rimuovi";
      rm.onclick = () => run(() => svc("DismissPending", m.client_id));
      item.append(rm);
    }
    pending.append(item);
  }
  show($("pending-box"), st.pending.length > 0);
}

async function loadMeetings() {
  if (!state?.signed_in) return;
  const items = (await run(() => svc("ListMeetings"))) || [];
  const list = $("meetings");
  list.replaceChildren();
  for (const m of items) {
    const item = li(`${m.title} · ${fmtDate(m.started_at)}`, MEETING[m.status] || m.status, m.status);
    if (m.status === "ready") {
      item.classList.add("clickable");
      item.onclick = () => openSummary(m.id);
    }
    list.append(item);
  }
  show($("meetings-empty"), items.length === 0);
}

function fillList(el, items, fmt) {
  el.replaceChildren();
  for (const it of items || []) {
    const item = document.createElement("li");
    item.textContent = fmt(it);
    const ref = it.refs?.[0];
    if (ref) {
      const ts = document.createElement("span");
      ts.className = "ts";
      ts.textContent = fmtDuration(ref.start_ms);
      item.append(ts);
    }
    el.append(item);
  }
  if (!items?.length) {
    const item = document.createElement("li");
    item.className = "muted";
    item.textContent = "Nessuno";
    el.append(item);
  }
}

async function openSummary(id) {
  const s = await run(() => svc("GetSummary", id));
  if (!s) return;
  currentSummary = s;
  $("s-title").textContent = s.title;
  $("s-overview").textContent = s.overview;
  fillList($("s-points"), s.key_points, (p) => p.text);
  fillList($("s-decisions"), s.decisions, (d) => d.text);
  fillList($("s-actions"), s.action_items, (a) =>
    a.text + (a.owner?.name ? ` — ${a.owner.name}` : "") + (a.due_date ? ` (entro ${a.due_date})` : ""));
  show($("s-email-box"), !!s.follow_up_email);
  if (s.follow_up_email) $("s-email").textContent = `${s.follow_up_email.subject}\n\n${s.follow_up_email.body}`;
  show($("s-transcript"), false);
  $("s-transcript-btn").textContent = "Mostra trascrizione";
  show($("view-home"), false);
  show($("view-summary"), true);
}

function closeSummary() {
  currentSummary = null;
  show($("view-summary"), false);
  render(state);
  loadMeetings();
}

function speakerName(sp) {
  if (sp.participant?.name) return sp.participant.name;
  if (sp.label === "me") return "Tu";
  const n = /^speaker_(\d+)$/.exec(sp.label);
  return n ? `Persona ${n[1]}` : sp.label;
}

async function toggleTranscript() {
  const box = $("s-transcript");
  if (!box.classList.contains("hidden")) {
    show(box, false);
    $("s-transcript-btn").textContent = "Mostra trascrizione";
    return;
  }
  const tr = await run(() => svc("GetTranscript", currentSummary.meeting_id));
  if (!tr) return;
  box.replaceChildren();
  for (const seg of tr.segments) {
    const p = document.createElement("p");
    const who = document.createElement("span");
    who.className = "who";
    who.textContent = speakerName(seg.speaker);
    const ts = document.createElement("span");
    ts.className = "ts";
    ts.textContent = fmtDuration(seg.start_ms);
    p.append(who, document.createTextNode(seg.text), ts);
    box.append(p);
  }
  show(box, true);
  $("s-transcript-btn").textContent = "Nascondi trascrizione";
}

// ---- wiring ----

$("sign-in").onclick = async () => {
  $("sign-in").disabled = true;
  await run(() => svc("SignIn"));
  $("sign-in").disabled = false;
  loadMeetings();
};
$("sign-out").onclick = () => run(() => svc("SignOut"));
$("start").onclick = () => run(async () => {
  await svc("StartRecording", $("title").value.trim(), "");
  $("title").value = "";
});
$("detected-record").onclick = () => run(() => svc("StartRecording", "", ""));
$("detected-dismiss").onclick = () => run(() => svc("DismissDetectedCall"));
$("pause").onclick = () => run(() => svc(state.recorder.state === "paused" ? "ResumeRecording" : "PauseRecording"));
$("stop").onclick = () => run(() => svc("StopRecording"));
$("discard").onclick = () => {
  if (confirm("Cancellare questa registrazione? L'audio registrato finora andrà perso.")) run(() => svc("DiscardRecording"));
};
$("note-form").onsubmit = (e) => {
  e.preventDefault();
  const text = $("note").value.trim();
  if (!text) return;
  run(async () => { await svc("AddNote", text); $("note").value = ""; toast("Nota aggiunta"); });
};
for (const b of document.querySelectorAll(".copy-consent")) {
  b.onclick = async () => { if (await run(() => svc("CopyConsentMessage"))) toast("Messaggio copiato: incollalo nella chat della riunione"); };
}
$("refresh").onclick = loadMeetings;
$("back").onclick = closeSummary;
$("s-copy-email").onclick = async () => { if (await run(() => svc("CopyText", $("s-email").textContent))) toast("Email copiata"); };
$("s-transcript-btn").onclick = toggleTranscript;
$("s-delete").onclick = () => {
  if (!confirm("Eliminare la riunione con trascrizione e riassunto? L'operazione non si può annullare.")) return;
  run(async () => { await svc("DeleteMeeting", currentSummary.meeting_id); closeSummary(); });
};

Events.On("state", (e) => render(e.data));
Events.On("levels", (e) => {
  $("lvl-mic").style.width = `${Math.round(e.data.mic * 100)}%`;
  $("lvl-system").style.width = `${Math.round(e.data.system * 100)}%`;
});
Events.On("meeting-ready", (e) => {
  toast(`Riassunto pronto: ${e.data.title}`);
  loadMeetings();
});

(async () => {
  const st = await run(() => svc("State"));
  if (st) render(st);
  loadMeetings();
})();
