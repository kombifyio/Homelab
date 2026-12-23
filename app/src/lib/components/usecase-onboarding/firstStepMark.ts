import type { Component } from "svelte";
import {
  UseCaseFirstStepMark,
  type UseCaseFirstStepKind,
} from "@kombiverselabs/ui/usecase";

type MarkProps = { size?: number };

/**
 * The guided setup takes a choice icon as a component it renders with only a
 * size. This binds a first step's kind and Kubi flag to the shared
 * UseCaseFirstStepMark and passes the size through as a live getter, so the
 * "Danach" choice shows the same mark as the step list.
 */
export function firstStepMark(
  kind: UseCaseFirstStepKind,
  agent: boolean,
): Component<MarkProps> {
  const mark = UseCaseFirstStepMark as unknown as (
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
