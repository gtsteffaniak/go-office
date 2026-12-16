import { test } from "node:test";
import assert from "node:assert/strict";
import { waitForLiveDictionary } from "./spell-worker-ready.ts";

const request = {
  probeId: "probe", language: 1033, control: "document", misspelling: "calibre", timeoutMs: 1000,
};

test("ready waits for a live dictionary response and forwards unrelated messages", async () => {
  let sent;
  let settled = false;
  const forwarded = [];
  const previous = (message) => forwarded.push(message);
  const worker = { oncommand: previous, command: (message) => { sent = message; } };
  const ready = waitForLiveDictionary(worker, request).then(() => { settled = true; });
  const unrelated = { ...sent, ParagraphId: "existing-paragraph", usrCorrect: [true, false] };
  worker.oncommand(unrelated);
  await Promise.resolve();
  assert.equal(settled, false);
  assert.deepEqual(forwarded, [unrelated]);
  assert.deepEqual(sent.usrLang, [1033, 1033]);
  worker.oncommand({ ...sent, usrCorrect: [true, false] });
  await ready;
  assert.equal(worker.oncommand, previous);
  assert.deepEqual(forwarded, [unrelated]);
});

test("a response without both correct classifications fails the dictionary gate", async () => {
  const previous = () => {};
  const worker = {
    oncommand: previous,
    command(message) { this.oncommand({ ...message, usrCorrect: [false, false] }); },
  };
  await assert.rejects(waitForLiveDictionary(worker, request), /not classified correctly/);
  assert.equal(worker.oncommand, previous);
});

test("no worker reply has a specific timeout and restores the observer", async () => {
  const previous = () => {};
  const worker = { oncommand: previous, command() {} };
  await assert.rejects(waitForLiveDictionary(worker, { ...request, timeoutMs: 5 }), /did not answer/);
  assert.equal(worker.oncommand, previous);
});
