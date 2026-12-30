"use strict";
const byId = id => document.getElementById(id);
const statusLine = byId("status");
byId("host").textContent = location.host;
let timer;

async function post(path, body) {
  const response = await fetch(path, {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(body)});
  if (!response.ok) throw new Error("Request expired or denied");
  return response.json();
}

function lock(message) {
  clearTimeout(timer);
  byId("items").replaceChildren();
  byId("login").hidden = false;
  byId("code").value = "";
  statusLine.textContent = message;
}

function add(parent, tag, text) {
  const element = document.createElement(tag);
  element.textContent = text;
  parent.append(element);
  return element;
}

function review({ticket, items}) {
  byId("login").hidden = true;
  statusLine.textContent = items.length ? "Confirm each decision with your passkey." : "No pending approvals.";
  timer = setTimeout(() => lock("Sign in again to continue."), 300000);
  const target = location.hash.slice(1);
  items.sort((a,b) => Number(b.ID === target) - Number(a.ID === target));
  if (target && !items.some(item => item.ID === target)) statusLine.textContent = "That request is no longer pending.";
  for (const item of items) {
    const card = add(byId("items"), "article", "");
    add(card, "h2", item.Kind + " · " + item.Stack);
    add(card, "p", item.Revision);
    add(card, "pre", item.Detail);
    add(card, "p", "Expires " + new Date(item.Expires).toLocaleString());
    for (const action of ["approve","reject"]) {
      add(card, "button", action === "approve" ? "Approve" : "Reject").onclick = () => authenticate(action, ticket, item.ID);
    }
  }
  add(byId("items"), "button", "Sign out").onclick = () => lock("Signed out.");
}

async function authenticate(action, ticket, id) {
  document.querySelectorAll("button").forEach(button => button.disabled = true);
  try {
    const code = byId("code").value;
    byId("code").value = "";
    const challenge = await post("/begin", {action, ticket, id, code});
    const options = challenge.options.publicKey;
    const credential = action === "enroll"
      ? await navigator.credentials.create({publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(options)})
      : await navigator.credentials.get({publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(options)});
    const result = await post("/finish", {ticket: challenge.ticket, response: credential.toJSON()});
    if (action === "login") review(result);
    else lock(action === "enroll" ? "Passkey registered. Sign in to review changes." : "Decision submitted. Check Herald for the result.");
  } catch {
    lock("Could not verify this request. Use a current browser and try again.");
  } finally {
    document.querySelectorAll("button").forEach(button => button.disabled = false);
  }
}
byId("signin").onclick = () => authenticate("login");
byId("register").onclick = () => authenticate("enroll");
window.addEventListener("pagehide", () => lock("Sign in again to continue."));
