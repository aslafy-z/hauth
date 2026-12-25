"use strict";

// The link that `hauth link` prints carries the key after its #.
const form = document.querySelector("#open");
const input = document.querySelector("#key");
const error = document.querySelector("#key-error");
const go = form.querySelector("button");
const loading = document.querySelector("#loading");

async function open(key) {
  error.textContent = "";
  go.disabled = true;
  loading.hidden = !form.hidden;
  try {
    const res = await fetch("/api/open", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ key }),
    });
    if (res.ok) {
      location.reload();
      return;
    }
    const why = (await res.json().catch(() => ({}))).error || `it did not open (${res.status})`;
    error.textContent = `${why[0].toUpperCase()}${why.slice(1)}.`;
  } catch {
    error.textContent = "hauth does not answer. Try again.";
    input.value = key; // it is no longer in the address
  }
  loading.hidden = true;
  go.disabled = false;
  form.hidden = false;
  input.focus();
}

// The whole link does too.
form.addEventListener("submit", (e) => { e.preventDefault(); open(input.value.split("#").pop()); });

// The link pasted here only changes what follows the #.
addEventListener("hashchange", () => location.reload());

const key = location.hash.slice(1);
// Out of the address bar.
history.replaceState(null, "", "/");
if (key) open(key);
else form.hidden = false;
