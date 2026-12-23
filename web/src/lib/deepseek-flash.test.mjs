import { deepSeekFlash1214Preset, isDeepSeekFlashModel } from "./deepseek-flash.ts";
import assert from "node:assert/strict";
import test from "node:test";

test("recognizes documented DeepSeek Flash aliases including 1214", () => {
  for (const model of [
    "deepseek-flash",
    "deepseek-v4-flash",
    "deepseek-v4.1-flash",
    "deepseek-v4.1-flash-1017",
    "DeepSeek-V4.1-Flash-1214",
    "deepseek/deepseek-v4.1-flash-1214",
  ]) {
    assert.equal(isDeepSeekFlashModel(model), true, model);
  }
  for (const model of ["deepseek-v4-pro", "my-deepseek-flash", "deepseek-v4.1-flash-1214-preview", ""]) {
    assert.equal(isDeepSeekFlashModel(model), false, model);
  }
});

test("Flash preset only changes the four settings advertised in the editor", () => {
  assert.deepEqual(deepSeekFlash1214Preset, {
    thinking_type: "enabled",
    reasoning_effort: "high",
    streaming: true,
    context_window_k: 128,
  });
});

test("Flash preset preserves the user's output limit and request field", () => {
  for (const current of [
    { max_tokens: 4096, max_tokens_field: "max_completion_tokens" },
    { max_tokens: 0, max_tokens_field: "" },
  ]) {
    const updated = { ...current, ...deepSeekFlash1214Preset };
    assert.equal(updated.max_tokens, current.max_tokens);
    assert.equal(updated.max_tokens_field, current.max_tokens_field);
  }
});
