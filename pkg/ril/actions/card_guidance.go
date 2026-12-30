package actions

// UserGuidance is what a person can do about a finished card, derived only
// from the closed summary codes of its public evidence (never from raw node
// output). It is read-side presentation: it is not stored, not part of the
// card's identity or revision, and not an input of any decision.
type UserGuidance struct {
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	NextSteps []string `json:"next_steps"`
}

// GuidanceForCard explains a refusal, backup check failure or warning on a
// retained backup observation. Otherwise it returns nil.
func GuidanceForCard(card *GovernedCard) *UserGuidance {
	if card == nil || card.Evidence == nil {
		return nil
	}
	has := map[string]bool{}
	for _, code := range card.Evidence.SummaryCodes {
		has[code] = true
	}
	if has["backup-retained-privileged-route-owner-decision-required"] {
		const warning = "These results describe the last verified Apply. The saved privileged access policy still needs the owner's decision; no route was changed."
		if guidance := backupCheckGuidance(has); guidance != nil && card.Evidence.Status != "succeeded" {
			guidance.Body += " " + warning
			return guidance
		}
		return &UserGuidance{
			Title:     "Backup status from the last verified Apply",
			Body:      warning,
			NextSteps: []string{"Do not treat this backup check as approval of remote administration."},
		}
	}
	if has["backup-retained-apply-unfinished"] {
		const warning = "These results describe the homelab as of its last finished change. A later change did not finish; apps it added are not in the backup yet."
		if guidance := backupCheckGuidance(has); guidance != nil && card.Evidence.Status != "succeeded" {
			guidance.Body += " " + warning
			return guidance
		}
		return &UserGuidance{
			Title:     "Backup of the last finished change",
			Body:      warning,
			NextSteps: []string{"Repeat the change that did not finish, then check the backup again."},
		}
	}
	if has["backup-own-application-unsettled"] {
		const warning = "The last change of one of your own apps did not finish, so its current data is not in the backup. Everything else is."
		if guidance := backupCheckGuidance(has); guidance != nil && card.Evidence.Status != "succeeded" {
			guidance.Body += " " + warning
			return guidance
		}
		return &UserGuidance{
			Title:     "One of your own apps is not in this backup",
			Body:      warning,
			NextSteps: []string{"Open the app and restart, update or remove it, then run the backup again."},
		}
	}
	if card.Evidence.Status == "succeeded" {
		return adoptedFunctionalCheckGuidance(has)
	}
	if has["stackkit-privileged-route-owner-decision-required"] {
		return &UserGuidance{
			Title: "The owner needs to decide how to reach administration",
			Body:  "The saved stack has a non-local privileged access policy without an explicit owner opt-in. StackKits cannot admit that specification.",
			NextSteps: []string{
				"The owner can choose local-only administration: it stops answering from outside the server's own network, and nothing else changes.",
				"Or the owner keeps it reachable from outside after a fresh second factor; every sign-in there then asks for an enrolled device and owner step-up.",
				"Until the owner decides, every other change to this stack is refused. An agent can prepare the choice from the stack's server details; only the owner confirms it, on the stack's server page in Homelab.",
			},
		}
	}
	if has["stackkit-restart-plan-changed"] {
		return &UserGuidance{
			Title: "The homelab was changed in the meantime",
			Body:  "The applied plan on the server changed after this restart was approved, so the application was not restarted.",
			NextSteps: []string{
				"Ask for the restart again against the current homelab state.",
			},
		}
	}
	if has["stackkit-adoption-consent-missing"] || has["stackkit-adoption-consent-superseded"] {
		return &UserGuidance{
			Title: "The approval for this application changed in the meantime",
			Body:  "This action was prepared under an approval of the household owner that is no longer in force, so nothing was sent to the server. The application keeps running unchanged.",
			NextSteps: []string{
				"Open the application's settings in Homelab. If an approval is missing, the owner gives it there with their own sign-in.",
				"Then ask for the action again.",
			},
		}
	}
	if has["stackkit-stale-operations-digest"] {
		return &UserGuidance{
			Title: "The server needs a newer StackKits release before this update",
			Body:  "The Homelab Guard on this server was updated since the last StackKits change, so Guard refused the update before running the older StackKits command; nothing was changed.",
			NextSteps: []string{
				"Wait for Homelab to install a newer StackKits release on the server, then start the update again.",
			},
		}
	}
	if card.Evidence.PrimitiveID != "check-backup" {
		return nil
	}
	return backupCheckGuidance(has)
}

func adoptedFunctionalCheckGuidance(has map[string]bool) *UserGuidance {
	switch {
	case has["ha-functional-auth-refused"]:
		return &UserGuidance{
			Title: "Restart completed, but Home Assistant read-only verification was refused",
			Body:  "The container restart succeeded, but the read-only Home Assistant functional check returned an authorization refusal. The incident remains open and permissions were not elevated.",
			NextSteps: []string{
				"Check or reconnect the read-only Home Assistant connection in Homelab.",
				"Keep the incident open until a fresh read-only functional check passes.",
			},
		}
	case has["ha-functional-unproven"]:
		return &UserGuidance{
			Title: "Restart completed; not yet confirmed that everything works",
			Body:  "The container restart succeeded and Home Assistant answers. That alone does not show that your devices and automations do what they should, so the incident stays open.",
			NextSteps: []string{
				"Check in Home Assistant that your devices and automations work as usual.",
				"Do not repeat the restart. Homelab does not close the incident on its own without proof.",
			},
		}
	case has["ha-functional-starting"], has["ha-functional-unreachable"], has["functional-check-pending"]:
		return &UserGuidance{
			Title: "Restart completed; awaiting Home Assistant functional check",
			Body:  "The container restart succeeded, but Home Assistant is still starting or not yet answering read-only checks. The incident stays open until functional verification passes.",
			NextSteps: []string{
				"Wait for Home Assistant Core to finish starting and re-run the read-only functional check.",
				"Do not repeat the restart while verification is pending.",
			},
		}
	case has["ha-functional-unhealthy"], has["functional-check-failed"]:
		return &UserGuidance{
			Title: "Restart completed, but Home Assistant functional check failed",
			Body:  "The container restarted, but the read-only Home Assistant Core or entity check reported an unhealthy state. The incident remains open.",
			NextSteps: []string{
				"Inspect Home Assistant logs and configuration before taking any further action.",
			},
		}
	case has["ha-functional-not-configured"], has["functional-check-not-run"]:
		return &UserGuidance{
			Title: "Restart completed; Home Assistant functional check not run",
			Body:  "The container restart succeeded, but no active read-only Home Assistant connection was available to verify Core health. The incident stays open.",
			NextSteps: []string{
				"Confirm Home Assistant login and controlled automation health, or attach a read-only Home Assistant connection.",
			},
		}
	}
	return nil
}

func backupCheckGuidance(has map[string]bool) *UserGuidance {
	switch {
	case has["stackkit-backup-not-configured"]:
		return &UserGuidance{
			Title: "No backup is set up on this server",
			Body:  "The server answered that it has no backup repository, so there is no snapshot or restore receipt to check.",
			NextSteps: []string{
				"Local backup belongs to every server, with or without a plan. Update the server and apply the stack again: current StackKits set the backup up and start its daily schedule by themselves.",
				"If it is still missing afterwards, run `stackkit backup ensure` on the server; it repeats the setup and names the reason.",
			},
		}
	case has["stackkit-invalid-stackspec"], has["stackkit-backup-retained-apply-unusable"], has["stackkit-privileged-route-owner-decision-required"]:
		return &UserGuidance{
			Title: "This server cannot be backed up",
			Body:  "Its StackKits release does not accept a field in the stored description of this home, so no backup runs.",
			NextSteps: []string{
				"Homelab gives the server the current StackKits command by itself; that one backs the home up from its last installation. Check again after an hour.",
				"If the check still fails, open the server's configuration: `stackkit backup status` names the field to correct. Apply the stack afterwards.",
			},
		}
	case has["stackkit-stack-not-applied"]:
		return &UserGuidance{
			Title: "Nothing is installed on this server yet",
			Body:  "The server answered that no StackKit installation was completed on it, so there is no backup to check.",
			NextSteps: []string{
				"Finish the installation of the stack in Homelab, then set up its backup and check again.",
			},
		}
	case has["stackkit-backup-source-unavailable"]:
		return &UserGuidance{
			Title: "This server makes no backup of its own",
			Body:  "The applied kit core on this server owns no local backup repository, so there is nothing here to check.",
			NextSteps: []string{
				"Modern Homelab: run the check on the home server, which makes the backup.",
				"Cloud Kit on the Coolify core: its recovery is the managed off-site backup; read it with the stack's backup status (get_backup_status).",
			},
		}
	case has["backup-repository-not-ready"]:
		return &UserGuidance{
			Title: "The backup repository is not ready",
			Body:  "The server reached its backup repository but it reports that it cannot take or restore a snapshot now.",
			NextSteps: []string{
				"Read the stack's backup status (get_backup_status) for the last failed backup run, its step and its error.",
				"On the server, `stackkit backup status` shows the repository state; `stackkit backup configure` carries an outdated configuration forward without a new secret.",
			},
		}
	case has["backup-snapshot-unverified"]:
		return &UserGuidance{
			Title: "No verified snapshot exists yet",
			Body:  "The backup repository is ready, but the server has no authenticated snapshot receipt: either no backup ran yet, or the receipts could not be verified.",
			NextSteps: []string{
				"Take the first snapshot: on a Basement Kit or Modern Homelab run `stackkit backup run` or ask for the backup action; a managed Cloud Kit takes it on its backup schedule.",
				"Check again afterwards. If receipts exist but are not verified, read the stack's backup status (get_backup_status) for the failing run.",
			},
		}
	case has["backup-snapshot-clock-skew"]:
		return &UserGuidance{
			Title:     "The newest snapshot is dated in the future",
			Body:      "The server's clock is behind the time recorded in its newest snapshot receipt, so the age of the backup cannot be trusted.",
			NextSteps: []string{"Correct the server's clock (time synchronisation), then check again."},
		}
	}
	return nil
}
