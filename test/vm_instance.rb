# VirtualBox VM names, and the e2e suite's internal network, get a suffix
# per checkout: a git worktree of the repository (where .git is a file) adds
# its directory name. Worktrees can then run the VM suites side by side
# without taking each other's VMs or IP addresses. The main checkout keeps
# the plain names. Host-side scripts find a VM through Vagrant's machine id
# (.vagrant/machines/<vm>/virtualbox/id), not its name.
module VMInstance
  ROOT = File.expand_path("..", __dir__)
  SUFFIX = File.file?(File.join(ROOT, ".git")) ? "-" + File.basename(ROOT).gsub(/[^A-Za-z0-9_.-]/, "-") : ""
end
