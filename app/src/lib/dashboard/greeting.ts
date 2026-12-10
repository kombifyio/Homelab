import { tr } from "#lib/i18n.svelte.js";
import { personFirstName } from "#lib/person-name.js";

/**
 * The line above the homelab's name, as on Cloud's home: the time of day and
 * the person's first name when the sign-in carries one.
 */
export function dashboardGreeting(now: Date = new Date()): string {
  const hour = now.getHours();
  const greeting =
    hour < 12
      ? tr("dashboard.greeting.morning")
      : hour < 17
        ? tr("dashboard.greeting.afternoon")
        : tr("dashboard.greeting.evening");
  // A sign-in without a name carries the email or a subject id there: greet
  // without it.
  const name = personFirstName();
  return name ? tr("dashboard.greeting.line", { greeting, name }) : greeting;
}
