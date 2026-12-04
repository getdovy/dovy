# dovy's shell setup for zsh: the zsh part of every installed recipe that
# has one, from /usr/share/dovy/shell/zsh. Each goes with its recipe.
# ~/.zshrc loads this with:  . /usr/share/dovy/shell/init.zsh
[[ -o interactive ]] || return
for _dovy_part in /usr/share/dovy/shell/zsh/*.zsh(N); do
	. "$_dovy_part"
done
unset _dovy_part
