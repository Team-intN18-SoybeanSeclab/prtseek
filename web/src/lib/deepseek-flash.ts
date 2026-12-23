export function isDeepSeekFlashModel(value: string): boolean {
  const model = value
    .trim()
    .toLowerCase()
    .replace(/^deepseek\//, "");
  return [
    "deepseek-flash",
    "deepseek-v4-flash",
    "deepseek-v4.1-flash",
    "deepseek-v4.1-flash-1017",
    "deepseek-v4.1-flash-1214",
  ].includes(model);
}

export const deepSeekFlash1214Preset = {
  thinking_type: "enabled",
  reasoning_effort: "high",
  streaming: true,
  context_window_k: 128,
} as const;
