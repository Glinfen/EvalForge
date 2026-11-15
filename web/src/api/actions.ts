import { useMutation } from "@tanstack/react-query";
import { useRef } from "react";
// Keys survive ambiguous failures. Editing the payload starts a new intent.
export function useAction<T, R>(
  perform: (input: T, key: string) => Promise<R>,
) {
  const intent = useRef({ body: "", key: "" });
  const pending = useRef<Promise<R> | null>(null);
  return useMutation({
    mutationFn: (input: T) => {
      if (pending.current) return pending.current;
      const body = JSON.stringify(input);
      if (intent.current.body !== body)
        intent.current = { body, key: crypto.randomUUID() };
      pending.current = perform(input, intent.current.key)
        .then((value) => {
          intent.current = { body: "", key: "" };
          return value;
        })
        .finally(() => {
          pending.current = null;
        });
      return pending.current;
    },
  });
}
export type Draft = {
  body: import("./client").Model<"ExperimentInput">;
  key: string;
};
const draftKey = "acp:pending-experiment:v1";
export function readDraft(): Draft | null {
  try {
    return JSON.parse(sessionStorage.getItem(draftKey) || "null");
  } catch {
    return null;
  }
}
export function saveDraft(body: Draft["body"]): Draft {
  const old = readDraft();
  const value =
    old && JSON.stringify(old.body) === JSON.stringify(body)
      ? old
      : { body, key: crypto.randomUUID() };
  sessionStorage.setItem(draftKey, JSON.stringify(value));
  return value;
}
export function clearDraft() {
  sessionStorage.removeItem(draftKey);
}
