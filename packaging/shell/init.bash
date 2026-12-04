# dovy's shell setup for bash: the bash part of every installed recipe that
# has one, from /usr/share/dovy/shell/bash. Each goes with its recipe.
# ~/.bashrc loads this with:  . /usr/share/dovy/shell/init.bash
case $- in *i*) ;; *) return ;; esac
for _dovy_part in /usr/share/dovy/shell/bash/*.bash; do
	[ -r "$_dovy_part" ] && . "$_dovy_part"
done
unset _dovy_part
