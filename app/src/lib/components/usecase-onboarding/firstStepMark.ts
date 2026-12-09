import type { Component } from "svelte";
import type { UseCaseFirstStepKind } from "#lib/wizard/useCaseOnboarding.js";
import FirstStepMark from "./FirstStepMark.svelte";

type MarkProps = { size?: number };

/**
 * The guided setup takes a choice icon as a component it renders with only a
 * size. This binds a first step's kind and Kubi flag to FirstStepMark and
 * passes the size through as a live getter, so the rendered mark stays the
 * shared one.
 */
export function firstStepMark(
  kind: UseCaseFirstStepKind,
  agent: boolean,
): Component<MarkProps> {
  const mark = FirstStepMark as unknown as (
    anchor: unknown,
    props: { size?: number; kind: UseCaseFirstStepKind; agent: boolean },
  ) => unknown;
  return ((anchor: unknown, props: MarkProps) =>
    mark(anchor, {
      get size() {
        return props.size;
      },
      kind,
      agent,
    })) as unknown as Component<MarkProps>;
}
