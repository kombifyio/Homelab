package jobs

import "github.com/kombifyio/homelab/internal/guardbootstrap"

func runtimeTargetBootstrapScript() string {
	return `set -u
log() { printf '%s\n' "$*"; }
if command -v sudo >/dev/null 2>&1 && [ "$(id -u)" != "0" ]; then SUDO="sudo -n"; else SUDO=""; fi
run_bounded() {
  seconds="$1"
  shift
  if command -v timeout >/dev/null 2>&1; then
    timeout "$seconds" "$@"
  else
    "$@"
  fi
}
docker_ready() {
  command -v docker >/dev/null 2>&1 && $SUDO docker info >/dev/null 2>&1
}
docker_firewall_ready() {
  ! command -v iptables >/dev/null 2>&1 ||
    $SUDO iptables --wait -t filter -S DOCKER-USER >/dev/null 2>&1
}
admit_docker_firewall() {
  docker_firewall_ready && return 0
  log "phase=docker_firewall status=repair"
  $SUDO systemctl restart docker >/dev/null 2>&1 || return 1
  for i in $(seq 1 20); do
    if docker_ready && docker_firewall_ready; then
      log "phase=docker_firewall status=repaired"
      return 0
    fi
    sleep 1
  done
  log "phase=docker_firewall status=failed"
  return 1
}
ufw_active() {
  command -v ufw >/dev/null 2>&1 && $SUDO ufw status 2>/dev/null | grep -q '^Status: active'
}
nftables_quiet() {
  ! $SUDO systemctl is-active --quiet nftables && ! $SUDO systemctl is-enabled --quiet nftables
}
ufw_nftables_ok() {
  if ufw_active; then nftables_quiet; else return 0; fi
}
# Apt install nftables enables the unit, which flushes the live nft ruleset
# including Docker's. Disable it on every bootstrap, not only first-boot, and
# restart Docker so compose Apply can recreate bridge NAT.
admit_ufw_nftables() {
  if ! ufw_active; then
    return 0
  fi
  $SUDO ufw allow 22/tcp >/dev/null 2>&1 || true
  if nftables_quiet; then
    return 0
  fi
  log "phase=nftables status=disable"
  $SUDO systemctl disable --now nftables >/dev/null 2>&1 || true
  if command -v docker >/dev/null 2>&1 && $SUDO systemctl is-active --quiet docker; then
    log "phase=nftables status=docker_restore"
    $SUDO systemctl restart docker >/dev/null 2>&1 || true
    for i in $(seq 1 20); do
      if docker_ready; then
        break
      fi
      sleep 1
    done
  fi
}
# ProtectSystem=strict makes the whole hierarchy read-only. Cloud host-security
# Apply writes sshd/apt drop-ins under /etc and StackKits evidence under
# /opt/stackkit. The pinned compose executor runs docker compose with a
# replaced environment, so the CLI homes under /root/.docker from passwd.
# ProtectHome=read-only turns that into EROFS; ProtectKernelTunables=yes
# does the same for sysctl. Host-security also preserves the execution channel
# under /home/kombify/.ssh. Probe the required writes in the live Guard namespace.
guard_namespace_can_write() {
  pid="$1"
  path="$2"
  [ -n "$pid" ] && [ "$pid" != "0" ] || return 1
  command -v nsenter >/dev/null 2>&1 || return 1
  $SUDO nsenter -t "$pid" -m -- /bin/sh -c "mkdir -p \"$(dirname "$path")\" && : > \"$path\" && rm -f \"$path\""
}
guard_sandbox_ready() {
  pid="$1"
  guard_namespace_can_write "$pid" /etc/ssh/sshd_config.d/.kombify-guard-write-probe &&
    guard_namespace_can_write "$pid" /opt/stackkit/.stackkit/.kombify-guard-write-probe &&
    guard_namespace_can_write "$pid" /root/.docker/.kombify-guard-write-probe &&
    guard_namespace_can_write "$pid" /home/kombify/.ssh/.kombify-guard-write-probe
}
admit_guard_host_writes() {
  unit=/etc/systemd/system/homelab-agent.service
  if ! $SUDO test -f "$unit"; then
    log "phase=guard_sandbox status=not_applicable"
    return 0
  fi
  # The privilege-split Guard daemon runs as its own unprivileged user and never
  # needs host writes; the privileged executor applies them. Loosening its
  # sandbox would undo the split, so it is never repaired here.
  if $SUDO grep -q '^User=kombify-guard' "$unit"; then
    log "phase=guard_sandbox status=not_applicable reason=privilege_split"
    return 0
  fi
  $SUDO mkdir -p /root/.docker /opt/stackkit/.stackkit /etc/ssh/sshd_config.d
  $SUDO mkdir -p -m 0700 /home/kombify/.ssh
  pid="$($SUDO systemctl show -p MainPID --value homelab-agent.service 2>/dev/null || true)"
  if guard_sandbox_ready "$pid" && ! $SUDO grep -q '^NoNewPrivileges=yes' "$unit"; then
    log "phase=guard_sandbox status=ready"
    return 0
  fi
  log "phase=guard_sandbox status=repair pid=$pid"
  $SUDO sed -i 's/^ProtectSystem=strict$/ProtectSystem=true/' "$unit"
  $SUDO sed -i 's/^NoNewPrivileges=yes$/NoNewPrivileges=no/' "$unit"
  $SUDO sed -i 's/^ProtectKernelTunables=yes$/ProtectKernelTunables=no/' "$unit"
  if ! $SUDO grep -q '^ProtectKernelTunables=' "$unit"; then
    $SUDO sed -i '/^ProtectSystem=/a ProtectKernelTunables=no' "$unit"
  fi
  desired='ReadWritePaths=/app /opt /usr/local/bin /usr/local/libexec /etc /usr /var /run /root/.docker /home/kombify/.ssh'
  if $SUDO grep -q '^ReadWritePaths=' "$unit"; then
    $SUDO sed -i "s|^ReadWritePaths=.*|$desired|" "$unit"
  else
    $SUDO sed -i "/^ProtectSystem=/a $desired" "$unit"
  fi
  desired_ro='ReadOnlyPaths=/etc/homelab -/root/my-homelab'
  if $SUDO grep -q '^ReadOnlyPaths=' "$unit"; then
    $SUDO sed -i "s|^ReadOnlyPaths=.*|$desired_ro|" "$unit"
  fi
  $SUDO systemctl daemon-reload
  $SUDO systemctl restart homelab-agent.service
  for i in $(seq 1 20); do
    if $SUDO systemctl is-active --quiet homelab-agent.service; then
      pid="$($SUDO systemctl show -p MainPID --value homelab-agent.service 2>/dev/null || true)"
      if guard_sandbox_ready "$pid"; then
        log "phase=guard_sandbox status=repaired"
        return 0
      fi
      log "phase=guard_sandbox status=failed reason=write_probe"
      return 1
    fi
    sleep 1
  done
  log "phase=guard_sandbox status=failed"
  return 1
}
` + runtimeTargetEnrolledAgentConvergenceScript + `host_prep_status=/var/lib/kombify/host-prep/v1.status
if [ -f "$host_prep_status" ]; then
  # The bootstrap context is the authority for this wait. Do not introduce a
  # shorter local timeout than the declared first-boot preparation contract;
  # cancellation of the SSH command remains bounded by that context.
  while :; do
    status=$(sed -n 's/^status=//p' "$host_prep_status" | tail -n 1)
    case "$status" in
      ready)
        log "phase=host_prep status=ready"
        break
        ;;
      failed)
        log "phase=host_prep status=failed"
        $SUDO systemctl status kombify-host-prep-v1.service --no-pager -l 2>&1 || true
        exit 1
        ;;
      *)
        log "phase=host_prep status=pending"
        sleep 2
        ;;
    esac
  done
fi
stackkit_ready() {
  docker_ready &&
    docker_firewall_ready &&
    command -v nft >/dev/null 2>&1 &&
    $SUDO systemctl is-enabled --quiet fail2ban &&
    $SUDO systemctl is-enabled --quiet unattended-upgrades &&
    $SUDO sshd -t >/dev/null 2>&1 &&
    ufw_nftables_ok &&
    ` + guardbootstrap.RenderExecutionChannelUserReadyTest("$SUDO") + ` &&
    [ -f /var/lib/kombify/host-prep/v2.status ] &&
    grep -qx 'status=ready' /var/lib/kombify/host-prep/v2.status
}
if [ -f /var/lib/kombify/host-prep/v2.status ]; then
  while :; do
    status=$(sed -n 's/^status=//p' /var/lib/kombify/host-prep/v2.status | tail -n 1)
    case "$status" in
      ready)
        if stackkit_ready; then
          log "phase=host_prep status=ready profile=v2"
          break
        fi
        log "phase=host_prep status=stale profile=v2"
        break
        ;;
      failed)
        # First-boot host-prep-v2 can fail on a missing /run/sshd privilege
        # directory. Treat that as stale so the repair path below can rerun.
        log "phase=host_prep status=repair profile=v2"
        $SUDO systemctl status kombify-host-prep-v2.service --no-pager -l 2>&1 || true
        break
        ;;
      *)
        log "phase=host_prep status=pending profile=v2"
        sleep 2
        ;;
    esac
  done
fi
if ! stackkit_ready; then
  log "phase=host_prep status=install profile=stackkit-ready-v2"
  $SUDO mkdir -p /var/lib/kombify/host-prep /etc/ssh/sshd_config.d /run/sshd
  $SUDO chmod 0755 /run/sshd >/dev/null 2>&1 || true
  printf 'status=pending\n' | $SUDO tee /var/lib/kombify/host-prep/v2.status >/dev/null
  if command -v apt-get >/dev/null 2>&1; then
    log "phase=apt_wait status=begin"
    for i in $(seq 1 30); do
      if ! pgrep -x apt >/dev/null 2>&1 && ! pgrep -x apt-get >/dev/null 2>&1 && ! pgrep -x dpkg >/dev/null 2>&1 && ! pgrep -x unattended-upgr >/dev/null 2>&1; then
        break
      fi
      sleep 2
    done
    log "phase=apt_wait status=done"
    run_bounded 180 $SUDO env DEBIAN_FRONTEND=noninteractive apt-get \
      -o DPkg::Lock::Timeout=120 -o Acquire::Retries=2 \
      -o Acquire::http::Timeout=25 -o Acquire::https::Timeout=25 update || true
    run_bounded 240 $SUDO env DEBIAN_FRONTEND=noninteractive apt-get \
      -o DPkg::Lock::Timeout=120 -o Acquire::Retries=2 \
      -o Acquire::http::Timeout=25 -o Acquire::https::Timeout=25 \
      install -y ca-certificates curl docker.io docker-compose-v2 nftables fail2ban unattended-upgrades openssh-server ||
      run_bounded 240 $SUDO env DEBIAN_FRONTEND=noninteractive apt-get \
        -o DPkg::Lock::Timeout=120 -o Acquire::Retries=2 \
        install -y nftables fail2ban unattended-upgrades openssh-server || true
  fi
  $SUDO systemctl enable --now docker >/dev/null 2>&1 || true
  # Install nftables for the nft binary. Do not start that service:
  # IONOS/Ubuntu cloud-init already owns incoming with ufw (allow 22).
  # Starting the service flushes that ruleset and can silence 22/443/ICMP.
  if command -v ufw >/dev/null 2>&1 && $SUDO ufw status 2>/dev/null | grep -q '^Status: active'; then
    $SUDO ufw allow 22/tcp >/dev/null 2>&1 || true
    $SUDO systemctl disable --now nftables >/dev/null 2>&1 || true
  fi
  $SUDO systemctl enable --now fail2ban >/dev/null 2>&1 || true
  $SUDO systemctl enable --now unattended-upgrades >/dev/null 2>&1 || true
  printf 'PasswordAuthentication no\nKbdInteractiveAuthentication no\n' | $SUDO tee /etc/ssh/sshd_config.d/zz-kombify-host-prep.conf >/dev/null
  $SUDO sshd -t >/dev/null 2>&1 || true
  $SUDO systemctl reload ssh >/dev/null 2>&1 || $SUDO systemctl reload sshd >/dev/null 2>&1 || true
  log "phase=execution_channel status=ensure user=` + guardbootstrap.ExecutionChannelUser + `"
` + guardbootstrap.RenderExecutionChannelUserProvisioning("$SUDO") + `
  if stackkit_ready || { docker_ready && command -v nft >/dev/null 2>&1 && $SUDO systemctl is-enabled --quiet fail2ban && $SUDO systemctl is-enabled --quiet unattended-upgrades; }; then
    printf 'status=ready\n' | $SUDO tee /var/lib/kombify/host-prep/v2.status >/dev/null
    log "phase=host_prep status=ready profile=stackkit-ready-v2"
  else
    printf 'status=failed\n' | $SUDO tee /var/lib/kombify/host-prep/v2.status >/dev/null
    log "phase=host_prep status=failed profile=stackkit-ready-v2"
    exit 1
  fi
fi
if docker_ready && $SUDO docker compose version --short >/dev/null 2>&1; then
  converge_enrolled_agent || exit 1
  log "phase=docker_ready status=already"
  log "docker_ready=already"
  docker --version || true
  exit 0
fi
if command -v cloud-init >/dev/null 2>&1; then
  log "phase=cloud_init status=wait_begin"
  run_bounded 20 cloud-init status --wait >/dev/null 2>&1 || true
  log "phase=cloud_init status=wait_done"
fi
apt_busy() {
  pgrep -x apt >/dev/null 2>&1 ||
  pgrep -x apt-get >/dev/null 2>&1 ||
  pgrep -x dpkg >/dev/null 2>&1 ||
  pgrep -x unattended-upgr >/dev/null 2>&1 ||
  systemctl is-active --quiet apt-daily.service 2>/dev/null ||
  systemctl is-active --quiet apt-daily-upgrade.service 2>/dev/null
}
wait_for_apt() {
  for i in $(seq 1 30); do
    if ! apt_busy; then return 0; fi
    sleep 2
  done
  return 1
}
apt_get() {
  seconds="$1"
  shift
  log "phase=apt_wait status=begin"
  wait_for_apt || true
  log "phase=apt_wait status=done"
  log "phase=apt_get command=$*"
  if run_bounded "$seconds" $SUDO env DEBIAN_FRONTEND=noninteractive apt-get \
    -o DPkg::Lock::Timeout=120 \
    -o Acquire::Retries=2 \
    -o Acquire::http::Timeout=25 \
    -o Acquire::https::Timeout=25 \
    -o Acquire::ForceIPv4=true \
    "$@"; then
    log "phase=apt_get status=done"
    return 0
  fi
  code="$?"
  log "phase=apt_get status=failed code=$code"
  return "$code"
}
if ! command -v apt-get >/dev/null 2>&1; then
  log "apt_get=missing"
else
  log "phase=docker_install method=apt"
  apt_get 180 update || true
  compose_pkg=""
  if apt-cache show docker-compose-v2 >/dev/null 2>&1; then
    compose_pkg="docker-compose-v2"
  elif apt-cache show docker-compose-plugin >/dev/null 2>&1; then
    compose_pkg="docker-compose-plugin"
  fi
  if [ -n "$compose_pkg" ]; then
    log "phase=docker_install compose_package=$compose_pkg"
    apt_get 240 install -y ca-certificates curl docker.io "$compose_pkg" ||
      apt_get 240 install -y ca-certificates curl docker.io || true
  else
    log "phase=docker_install compose_package=none"
    apt_get 240 install -y ca-certificates curl docker.io || true
  fi
fi
if ! $SUDO docker compose version --short >/dev/null 2>&1; then
  log "phase=compose_install status=begin"
  if run_bounded 1980 $SUDO env KOMBIFY_RUNTIME_APT_FORCE_IPV4=1 KOMBIFY_RUNTIME_APT_UPDATED=1 sh -s <<'KOMBIFY_RUNTIME_COMPOSE'
` + runtimeComposePrerequisiteScript + `KOMBIFY_RUNTIME_COMPOSE
  then log "phase=compose_install status=done"
  else log "phase=compose_install status=failed"; fi
fi
if ! command -v docker >/dev/null 2>&1; then
  if ! command -v curl >/dev/null 2>&1; then
    log "curl=missing"
    exit 1
  fi
  log "phase=docker_install method=get_docker"
  run_bounded 180 curl --connect-timeout 10 --max-time 120 -fsSL https://get.docker.com -o /tmp/get-docker.sh
  run_bounded 240 $SUDO sh /tmp/get-docker.sh
fi
if [ "$(id -u)" != "0" ]; then
  $SUDO usermod -aG docker "$(id -un)" || true
fi
$SUDO systemctl enable --now docker >/dev/null 2>&1 || true
log "phase=docker_ready status=wait_begin"
for i in $(seq 1 60); do
  if docker_ready && $SUDO docker compose version --short >/dev/null 2>&1; then
    converge_enrolled_agent || exit 1
    log "phase=docker_ready status=ready"
    log "docker_ready=installed"
    $SUDO docker --version || true
    $SUDO docker compose version || true
    exit 0
  fi
  sleep 2
done
log "phase=docker_status status=failed"
$SUDO systemctl status docker --no-pager -l 2>&1 || true
if ! $SUDO docker info || ! $SUDO docker compose version --short; then
  log "docker_ready=failed"
  exit 1
fi
converge_enrolled_agent || exit 1`
}
