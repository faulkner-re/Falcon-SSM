"use strict";

const csrfToken = document.querySelector('meta[name="csrf-token"]').content;
const refreshSeconds = Number(document.querySelector('meta[name="refresh-seconds"]').content) || 300;
const RELOAD_PENDING_KEY = "falcon-ssm-reload-pending";
const SERVICE_STATE_PHRASES = {
  active: "running",
  inactive: "stopped",
  failed: "stopped after an error",
  activating: "starting",
  deactivating: "stopping",
  reloading: "reloading",
  unknown: "in an unknown state",
};
// Tones pick the status colors in style.css. States not listed here stay neutral.
const SERVICE_STATE_TONES = {
  active: "ok",
  inactive: "danger",
  failed: "danger",
  activating: "warning",
  deactivating: "warning",
  reloading: "warning",
};
const USAGE_WARNING_PERCENT = 75;
const USAGE_DANGER_PERCENT = 90;
const DEPLOY_POLL_MS = 3000;
const DEPLOY_RESULT_LABELS = { running: "Deploying", succeeded: "Deployed", failed: "Deployment failed" };
const DEPLOY_RESULT_TONES = { running: "warning", succeeded: "ok", failed: "danger" };
const SITE_TYPE_LABELS = { static: "Static site", reverse_proxy: "Reverse proxy", redirect: "Redirect" };
const MUTATING_CONTROLS = 
  "[data-caddy-action], #add-site-form button[type=submit], button[data-site-id]:not([data-row-action=log])";
const NETWORK_ERROR_TEXT = "Could not reach the server. Check your connection.";
const UNEXPECTED_RESPONSE_TEXT = "Unexpected response from the server.";

const topbar = document.getElementById("topbar");
const serviceStat = document.getElementById("service-stat");
const caddyStatusCell = document.getElementById("stat-caddy");
const packageUpdatesCell = document.getElementById("stat-package-updates");
const pendingNote = document.getElementById("pending-note");
const statusRegion = document.getElementById("status-region");
const errorRegion = document.getElementById("error-region");
const dismissButton = document.getElementById("dismiss-notice");
const mainElement = document.getElementById("main");
const sitesHeading = document.getElementById("sites-heading");
const sitesBody = document.getElementById("sites-body");
const addSiteForm = document.getElementById("add-site-form");
const siteDomainInput = document.getElementById("site-domain");
const siteTypeSelect = document.getElementById("site-type");
const siteUpstreamInput = document.getElementById("site-upstream");
const siteWwwCheckbox = document.getElementById("site-www");
const wwwRow = document.getElementById("www-row");
const wwwExample = document.getElementById("www-example");
const upstreamRow = document.getElementById("upstream-row");
const caddyfileDialog = document.getElementById("caddyfile-dialog");
const caddyfileContent = document.getElementById("caddyfile-content");
const deployDialog = document.getElementById("deploy-dialog");
const deployTitle = document.getElementById("deploy-title");
const deploySummary = document.getElementById("deploy-summary");
const deployLog = document.getElementById("deploy-log");
const confirmDialog = document.getElementById("confirm-dialog");
const confirmTitle = document.getElementById("confirm-title");
const confirmText = document.getElementById("confirm-text");
const confirmAccept = document.getElementById("confirm-accept");
const confirmCancel = document.getElementById("confirm-cancel");

let lastSitesSnapshot = null;
let pollErrorText = null;
let errorRegionFromPoll = false;
let mutationInFlight = false;
let latestRefreshId = 0;
let deployPollTimer = null;

function labelFor(labels, key) {
  return Object.hasOwn(labels, key) ? labels[key] : key;
}

function isReloadPending() {
  return sessionStorage.getItem(RELOAD_PENDING_KEY) === "1";
}

function applyReloadPending() {
  const isPending = isReloadPending();
  topbar.classList.toggle("is-pending", isPending);
  pendingNote.hidden = !isPending;
}

function setReloadPending(isPending) {
  if (isPending) {
    sessionStorage.setItem(RELOAD_PENDING_KEY, "1");
  } else {
    sessionStorage.removeItem(RELOAD_PENDING_KEY);
  }
  applyReloadPending();
}

function updateDismissVisibility() {
  dismissButton.hidden = statusRegion.textContent === "" && errorRegion.textContent === "";
}

// A region takes keyboard focus only while its text overflows the capped height,
// so a long message can be scrolled without a mouse.
function setRegionText(region, text) {
  region.textContent = text;
  const overflows = text !== "" && region.scrollHeight > region.clientHeight;
  if (overflows) {
    region.setAttribute("tabindex", "0");
  } else {
    region.removeAttribute("tabindex");
  }
}

// Showing a message in one region clears the other, so only one result is on screen.
// A user message also clears the remembered poll error, so that error can be
// reported again on a later poll.
function showNotice(text, isError, fromPoll = false) {
  const shownRegion = isError ? errorRegion : statusRegion;
  const otherRegion = isError ? statusRegion : errorRegion;
  if (!fromPoll) {
    pollErrorText = null;
  }
  setRegionText(otherRegion, "");
  setRegionText(shownRegion, isError ? `Error: ${text}` : text);
  errorRegionFromPoll = isError && fromPoll;
  updateDismissVisibility();
}

function clearNotices() {
  setRegionText(statusRegion, "");
  setRegionText(errorRegion, "");
  errorRegionFromPoll = false;
  pollErrorText = null;
  updateDismissVisibility();
}

function userMessageVisible() {
  return statusRegion.textContent !== "" || (errorRegion.textContent !== "" && !errorRegionFromPoll);
}

// A polling error is announced once. It never replaces a visible user message;
// in that case it is not marked as announced, so the next poll reports it.
function reportPollError(text) {
  if (text === pollErrorText) {
    return;
  }
  if (userMessageVisible()) {
    return;
  }
  pollErrorText = text;
  showNotice(text, true, true);
}

// A successful poll clears an earlier polling error only, never a user's result.
function clearPollError() {
  if (pollErrorText === null) {
    return;
  }
  pollErrorText = null;
  if (!errorRegionFromPoll) {
    return;
  }
  setRegionText(errorRegion, "");
  errorRegionFromPoll = false;
  updateDismissVisibility();
}

async function apiRequest(path, method, body) {
  const options = { method, headers: { "X-CSRF-Token": csrfToken } };
  if (body !== undefined) {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(body);
  }
  let response;
  try {
    response = await fetch(path, options);
  } catch {
    throw new Error(NETWORK_ERROR_TEXT);
  }
  if (response.status === 401) {
    window.location.assign("/login");
    throw new Error("Session expired.");
  }
  const data = await response.json().catch(() => ({}));
  if (!response.ok) {
    throw new Error(data.error || `Request failed (${response.status}).`);
  }
  return data;
}

function setMutationBusy(isBusy) {
  mutationInFlight = isBusy;
  for (const control of document.querySelectorAll(MUTATING_CONTROLS)) {
    if (isBusy) {
      control.setAttribute("aria-disabled", "true");
    } else {
      control.removeAttribute("aria-disabled");
    }
  }
}

// Runs one mutating action at a time across the whole page. aria-disabled (not
// disabled) keeps focus on the control while the request is in flight.
async function runMutation(task) {
  if (mutationInFlight) {
    return false;
  }
  setMutationBusy(true);
  try {
    const message = await task();
    if (message) {
      showNotice(message, false);
    }
    return true;
  } catch (error) {
    showNotice(error.message, true);
    return false;
  } finally {
    setMutationBusy(false);
  }
}

// One shared confirmation dialog. Resolves true or false, and removes its
// listeners on every exit so repeated use does not leak or resolve early.
function askConfirmation({ title, body, confirmLabel }) {
  if (confirmDialog.open) {
    return Promise.resolve(false);
  }
  return new Promise((resolve) => {
    const controller = new AbortController();
    const listenOptions = { signal: controller.signal };
    const settle = (answer) => {
      controller.abort();
      if (confirmDialog.open) {
        confirmDialog.close();
      }
      resolve(answer);
    };
    confirmAccept.addEventListener("click", () => settle(true), listenOptions);
    confirmCancel.addEventListener("click", () => settle(false), listenOptions);
    confirmDialog.addEventListener(
      "cancel",
      (event) => {
        event.preventDefault();
        settle(false);
      },
      listenOptions,
    );
    confirmTitle.textContent = title;
    confirmText.textContent = body;
    confirmAccept.textContent = confirmLabel;
    confirmDialog.showModal();
    confirmCancel.focus();
  });
}

function createCell(tagName, role, label, text) {
  const cell = document.createElement(tagName);
  cell.setAttribute("role", role);
  if (label) {
    cell.dataset.label = label;
  }
  cell.textContent = text;
  return cell;
}

function buildEmptyRow() {
  const row = document.createElement("tr");
  row.setAttribute("role", "row");
  const cell = createCell("td", "cell", "", "No managed sites yet.");
  cell.colSpan = 4;
  cell.className = "empty-cell";
  row.append(cell);
  return row;
}

function buildDomainLink(domain) {
  const link = document.createElement("a");
  link.href = `https://${domain}`;
  link.target = "_blank";
  link.rel = "noopener noreferrer";
  link.textContent = domain;
  return link;
}

// Marks an apex domain that redirects to its www site, which serves the files.
function buildWwwBadge() {
  const badge = document.createElement("span");
  badge.className = "badge";
  const context = document.createElement("span");
  context.className = "visually-hidden";
  context.textContent = "redirects to ";
  badge.append(context, "www");
  return badge;
}

function buildTypeTag(siteType) {
  const tag = document.createElement("span");
  tag.className = "type-tag";
  tag.dataset.siteType = siteType;
  tag.textContent = labelFor(SITE_TYPE_LABELS, siteType);
  return tag;
}

function formatCount(count, unit) {
  return `${count} ${unit}${count === 1 ? "" : "s"}`;
}

function describeDeployment(last) {
  const parts = [labelFor(DEPLOY_RESULT_LABELS, last.result)];
  if (last.commit) {
    parts.push(last.commit.slice(0, 7));
  }
  parts.push(new Date(last.started_at).toLocaleString([], { dateStyle: "medium", timeStyle: "short" }));
  if (last.result !== "running") {
    parts.push(formatCount(last.duration_seconds, "second"));
  }
  return parts.join(", ");
}

function buildDeployNote(deploy) {
  const note = document.createElement("span");
  note.className = "deploy-note";
  note.textContent = deploy.last ? describeDeployment(deploy.last) : `Not deployed yet. Source: ${deploy.repo}`;
  if (deploy.last) {
    note.dataset.tone = labelFor(DEPLOY_RESULT_TONES, deploy.last.result);
  }
  return note;
}

function buildRowButton(site, action, text, className, onClick) {
  const button = document.createElement("button");
  button.type = "button";
  button.textContent = text;
  button.className = className;
  button.setAttribute("aria-label", `${text} ${site.domains.join(", ")}`);
  button.dataset.siteId = site.id;
  button.dataset.rowAction = action;
  if (mutationInFlight && button.matches(MUTATING_CONTROLS)) {
    button.setAttribute("aria-disabled", "true");
  }
  button.addEventListener("click", () => onClick(site));
  return button;
}

function buildSiteRow(site) {
  const row = document.createElement("tr");
  row.setAttribute("role", "row");

  const domainCell = createCell("th", "rowheader", "", "");
  domainCell.setAttribute("scope", "row");
  site.domains.forEach((domain, index) => {
    if (index > 0) {
      domainCell.append(", ");
    }
    domainCell.append(buildDomainLink(domain));
  });
  if (site.www_redirect) {
    domainCell.append(" ", buildWwwBadge());
  }

  if (site.deploy) {
    domainCell.append(buildDeployNote(site.deploy));
  }

  // No visible label on phones: the button text explains itself.
  const actionCell = createCell("td", "cell", "", "");
  const actions = document.createElement("div");
  actions.className = "row-actions";
  if (site.deploy) {
    actions.append(buildRowButton(site, "deploy", "Deploy", "button-secondary", handleDeployClick));
  }
  if (site.deploy?.last) {
    actions.append(buildRowButton(site, "log", "Log", "button-secondary", openDeployLog));
  }
  actions.append(buildRowButton(site, "remove", "Remove", "button-danger-outline", handleRemoveClick));
  actionCell.append(actions);

  const typeCell = createCell("td", "cell", "Type", "");
  typeCell.append(buildTypeTag(site.type));

  row.append(
    domainCell,
    typeCell,
    createCell("td", "cell", "Site ID", site.id),
    actionCell,
  );
  return row;
}

function findRowButton(siteId, action) {
  const buttons = Array.from(sitesBody.querySelectorAll("button[data-site-id]"));
  return buttons.find((button) => button.dataset.siteId === siteId && button.dataset.rowAction === action) ?? null;
}

// Re-renders only when the data changed. Focus on a row button that survives
// is restored to the new button; if it is gone, focus moves to the heading.
function renderSites(sites) {
  const snapshot = JSON.stringify(sites);
  if (snapshot === lastSitesSnapshot) {
    return;
  }
  lastSitesSnapshot = snapshot;

  const focusWasInTable = sitesBody.contains(document.activeElement);
  const { siteId: focusedSiteId, rowAction: focusedAction } = focusWasInTable ? document.activeElement.dataset : {};

  sitesBody.replaceChildren();
  if (sites.length === 0) {
    sitesBody.append(buildEmptyRow());
  }
  for (const site of sites) {
    sitesBody.append(buildSiteRow(site));
  }

  if (!focusWasInTable) {
    return;
  }
  const restored = focusedSiteId === undefined ? null : findRowButton(focusedSiteId, focusedAction);
  (restored ?? sitesHeading).focus();
}

function usageTone(percent) {
  if (percent >= USAGE_DANGER_PERCENT) {
    return "danger";
  }
  return percent >= USAGE_WARNING_PERCENT ? "warning" : "ok";
}

// Shows a percentage as text and as a bar. The CSP blocks style attributes in
// markup, but setting a style property from script is allowed.
function renderUsage(name, percent) {
  const fill = document.getElementById(`meter-${name}`);
  document.getElementById(`stat-${name}`).textContent = percent === null ? "n/a" : `${percent}%`;
  fill.style.width = `${percent ?? 0}%`;
  fill.dataset.tone = usageTone(percent ?? 0);
}

function renderStatus(data) {
  const servicePhrase = labelFor(SERVICE_STATE_PHRASES, data.caddy_status);
  caddyStatusCell.textContent = servicePhrase.charAt(0).toUpperCase() + servicePhrase.slice(1);
  serviceStat.dataset.tone = labelFor(SERVICE_STATE_TONES, data.caddy_status);
  applyReloadPending();
  renderUsage("cpu", data.stats.cpu_percent);
  renderUsage("memory", data.stats.memory_percent);
  document.getElementById("stat-disk").textContent =
    data.stats.disk_free_gb === null ? "n/a" : `${data.stats.disk_free_gb} GB`;
  document.getElementById("stat-uptime").textContent = data.stats.uptime ?? "n/a";
  packageUpdatesCell.textContent = data.stats.package_updates ?? "n/a";
  packageUpdatesCell.classList.toggle("has-updates", data.stats.package_updates > 0);
  document.getElementById("stat-server-time").textContent = data.stats.server_time ?? "n/a";
  document.getElementById("log-output").textContent = data.log_lines.join("\n") || "(no log lines)";
  document.getElementById("updated-at").textContent = new Date().toLocaleTimeString();
  renderSites(data.sites);
  watchDeployment(data.sites);
}

// The full status only refreshes every few minutes, so a running deployment is
// polled on its own until it ends. The server runs one deployment at a time.
function watchDeployment(sites) {
  window.clearTimeout(deployPollTimer);
  const running = sites.find((site) => site.deploy?.last?.result === "running");
  if (running) {
    deployPollTimer = window.setTimeout(() => pollDeployment(running, sites), DEPLOY_POLL_MS);
  }
}

async function pollDeployment(site, sites) {
  let last = null;
  try {
    const data = await apiRequest(`/api/sites/${encodeURIComponent(site.id)}/deploy`, "GET");
    last = data.deploy.last;
  } catch (error) {
    reportPollError(error.message);
  }
  if (last === null || last.result === "running") {
    watchDeployment(sites);
    return;
  }
  const domainLabel = site.domains.join(", ");
  if (last.result === "succeeded") {
    showNotice(`Deployed ${domainLabel}.`, false);
  } else {
    showNotice(`${domainLabel} was not deployed: ${last.error}`, true);
  }
  await refresh();
}

function isStatusPayload(data) {
  return (
    Boolean(data) &&
    typeof data.caddy_status === "string" &&
    typeof data.stats === "object" &&
    data.stats !== null &&
    Array.isArray(data.log_lines) &&
    Array.isArray(data.sites)
  );
}

// Only the newest refresh may change the page. Older responses and errors are ignored.
async function refresh() {
  latestRefreshId += 1;
  const refreshId = latestRefreshId;
  let data = null;
  try {
    data = await apiRequest("/api/status", "GET");
  } catch (error) {
    if (refreshId === latestRefreshId) {
      reportPollError(error.message);
    }
    return;
  }
  if (refreshId !== latestRefreshId) {
    return;
  }
  if (!isStatusPayload(data)) {
    reportPollError(UNEXPECTED_RESPONSE_TEXT);
    return;
  }
  clearPollError();
  renderStatus(data);
}

async function handleServiceClick(button) {
  if (mutationInFlight) {
    return;
  }
  const action = button.dataset.caddyAction;
  await runMutation(async () => {
    const result = await apiRequest(`/api/caddy/${action}`, "POST", {});
    if (action === "reload") {
      setReloadPending(false);
    }
    return result.message;
  });
  await refresh();
}

async function handleRemoveClick(site) {
  if (mutationInFlight) {
    return;
  }
  const domainLabel = site.domains.join(", ");
  // A www redirect row stands for two blocks: the apex redirect and the www site.
  const removedLabel = site.www_redirect ? `${domainLabel} and www.${domainLabel} are` : `${domainLabel} is`;
  // Only static sites have web files on disk; proxies and redirects have none.
  const filesNote = site.type === "static" ? " Its web files stay on disk." : "";
  const confirmed = await askConfirmation({
    title: `Remove ${domainLabel}?`,
    body: `${removedLabel} taken out of the Caddyfile.${filesNote}`,
    confirmLabel: "Remove site",
  });
  if (!confirmed) {
    // The table may have re-rendered while the dialog was open, so focus the current button.
    (findRowButton(site.id, "remove") ?? sitesHeading).focus();
    return;
  }
  const removed = await runMutation(async () => {
    const result = await apiRequest(`/api/sites/${encodeURIComponent(site.id)}`, "DELETE");
    setReloadPending(true);
    return result.message;
  });
  await refresh();
  if (removed) {
    sitesHeading.focus();
  }
}

async function handleDeployClick(site) {
  if (mutationInFlight) {
    return;
  }
  const domainLabel = site.domains.join(", ");
  // Only the first deployment can replace files that did not come from the repository.
  const confirmed =
    site.deploy.last !== null ||
    (await askConfirmation({
      title: `Deploy ${domainLabel}?`,
      body: `All files of this site are replaced with the ones from ${site.deploy.repo}.`,
      confirmLabel: "Deploy site",
    }));
  if (confirmed) {
    await runMutation(async () => {
      const result = await apiRequest(`/api/sites/${encodeURIComponent(site.id)}/deploy`, "POST", {});
      return result.message;
    });
    await refresh();
  }
  (findRowButton(site.id, "deploy") ?? sitesHeading).focus();
}

// Viewing a log is read-only, so it is not blocked by the mutation guard.
async function openDeployLog(site) {
  try {
    const data = await apiRequest(`/api/sites/${encodeURIComponent(site.id)}/deploy`, "GET");
    const { last, repo, branch } = data.deploy;
    deployTitle.textContent = `Last deployment of ${site.domains.join(", ")}`;
    deploySummary.textContent = `${describeDeployment(last)}. Started by ${last.user} from ${repo}, branch ${branch}.`;
    deployLog.textContent = data.log || (last.result === "running" ? "The log appears when the deployment ends." : "(no log)");
    deployDialog.showModal();
  } catch (error) {
    showNotice(error.message, true);
  }
}

function isApexDomain(domain) {
  return domain.split(".").length === 2;
}

function toggleFormOptions() {
  const domain = siteDomainInput.value.trim().toLowerCase();
  const isStatic = siteTypeSelect.value === "static";
  upstreamRow.hidden = isStatic;
  siteUpstreamInput.required = !isStatic;
  const showWww = isStatic && isApexDomain(domain);
  wwwRow.hidden = !showWww;
  if (!showWww) {
    siteWwwCheckbox.checked = false;
  }
  wwwExample.textContent = domain.replaceAll(".", "-") || "domain";
}

async function handleAddSubmit(event) {
  event.preventDefault();
  if (mutationInFlight) {
    return;
  }
  const added = await runMutation(async () => {
    const result = await apiRequest("/api/sites", "POST", {
      domain: addSiteForm.elements.domain.value,
      site_type: addSiteForm.elements.site_type.value,
      upstream: addSiteForm.elements.upstream.value,
      redirect_to_www: addSiteForm.elements.redirect_to_www.checked,
    });
    setReloadPending(true);
    addSiteForm.reset();
    toggleFormOptions();
    return result.message;
  });
  await refresh();
  if (added) {
    siteDomainInput.focus();
  }
}

// Viewing the Caddyfile is read-only, so it is not blocked by the mutation guard.
async function openCaddyfile() {
  try {
    const data = await apiRequest("/api/caddyfile", "GET");
    caddyfileContent.textContent = data.content;
    caddyfileDialog.showModal();
  } catch (error) {
    showNotice(error.message, true);
  }
}

function clearAllNotices() {
  clearNotices();
  mainElement.focus();
}

document.getElementById("close-caddyfile").addEventListener("click", () => caddyfileDialog.close());
document.getElementById("close-deploy").addEventListener("click", () => deployDialog.close());
dismissButton.addEventListener("click", clearAllNotices);
siteTypeSelect.addEventListener("change", toggleFormOptions);
siteDomainInput.addEventListener("input", toggleFormOptions);
addSiteForm.addEventListener("submit", handleAddSubmit);
document.getElementById("view-caddyfile").addEventListener("click", openCaddyfile);

for (const button of document.querySelectorAll("[data-caddy-action]")) {
  button.addEventListener("click", () => handleServiceClick(button));
}

applyReloadPending();
toggleFormOptions();
refresh();
window.setInterval(refresh, refreshSeconds * 1000);
