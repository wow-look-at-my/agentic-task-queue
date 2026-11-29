# The copy belongs to the user of the container, so the program can replace its own file when it starts.
d=$(mktemp -d) && cp /atq-shim "$d/atq" && chmod 755 "$d/atq" && "$d/atq" shim run --self "$d/atq"
