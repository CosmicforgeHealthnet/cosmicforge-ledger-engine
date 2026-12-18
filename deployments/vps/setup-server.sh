#!/usr/bin/env bash
# Run once as root on a new Ubuntu 24.04 VPS: bash setup-server.sh "<GitHub Actions public key>"
set -euo pipefail
key="${1:?public SSH key used by GitHub Actions}"
[[ $EUID -eq 0 ]] || { echo "Run as root"; exit 1; }
# Installing packages can restart Docker and change the firewall, which would interrupt other applications.
if command -v docker >/dev/null && [[ -n "$(docker ps -q)" ]]; then echo "Refused: this server already runs containers. Follow docs/VPS.md instead."; exit 1; fi
[[ "$key" == ssh-ed25519\ * ]] || { echo "An ssh-ed25519 public key is required"; exit 1; }
export DEBIAN_FRONTEND=noninteractive
apt-get update -q
apt-get install -yq ca-certificates curl gnupg ufw fail2ban unattended-upgrades
install -m 0755 -d /etc/apt/keyrings
curl -fsSL --proto '=https' https://download.docker.com/linux/ubuntu/gpg | gpg --dearmor --yes -o /etc/apt/keyrings/docker.gpg
curl -fsSL --proto '=https' https://packages.doppler.com/public/cli/gpg.DE2A7741A397C129.key | gpg --dearmor --yes -o /etc/apt/keyrings/doppler.gpg
chmod a+r /etc/apt/keyrings/*.gpg
. /etc/os-release
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu $VERSION_CODENAME stable" > /etc/apt/sources.list.d/docker.list
echo "deb [signed-by=/etc/apt/keyrings/doppler.gpg] https://packages.doppler.com/public/cli/deb/debian any-version main" > /etc/apt/sources.list.d/doppler.list
apt-get update -q
apt-get install -yq docker-ce docker-ce-cli containerd.io docker-compose-plugin doppler
# Membership of the docker group is equivalent to root: protect this key like the root password.
id deploy >/dev/null 2>&1 || adduser --disabled-password --gecos "" deploy
usermod -aG docker deploy
install -d -o deploy -g deploy -m 0700 /home/deploy/.ssh
printf '%s\n' "$key" > /home/deploy/.ssh/authorized_keys
chown deploy:deploy /home/deploy/.ssh/authorized_keys; chmod 600 /home/deploy/.ssh/authorized_keys
install -d -o deploy -g deploy -m 0750 /opt/cufs
printf 'APT::Periodic::Update-Package-Lists "1";\nAPT::Periodic::Unattended-Upgrade "1";\n' > /etc/apt/apt.conf.d/20auto-upgrades
ufw default deny incoming; ufw default allow outgoing
ufw allow OpenSSH; ufw allow 80/tcp; ufw allow 443/tcp; ufw --force enable
echo "Done. Next: store this server's Doppler token, then turn off SSH passwords (see docs/VPS.md)."
