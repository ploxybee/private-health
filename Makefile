.PHONY: deploy deploy-server backup
HERMES_SSH ?= root@138.199.134.91
HERMES_SSH_KEY ?= $(HOME)/.ssh/hetzner
HERMES_CHECKOUT ?= /home/hermes/private-health

deploy:
	ssh -i "$(HERMES_SSH_KEY)" "$(HERMES_SSH)" sudo -iu hermes make -C "$(HERMES_CHECKOUT)" deploy-server

deploy-server:
	./deploy/update.sh

backup:
	./deploy/backup.sh
