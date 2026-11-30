# findings

The findings database server and its web page. See main.go for how it works.

The live source is `~/findings-app` on the findings VM, seeded from this
directory once; Dan works on it there with that VM's claude. Its commits come
back to spawn with the hourly backups. To fold them into this copy:

    ../findings-pull

which fetches the VM's latest backed-up commits and copies its files here,
for a dream commit. vm-web builds the server it ships from this directory only
when the VM has no Go or can't build its own copy.
