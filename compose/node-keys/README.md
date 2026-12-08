# The compose stack's node keys

One pair per node, in hex: `.key` is libsodium's ed25519 secret key (the
32-byte seed, then the public key, 64 bytes, 128 hex characters), `.pub` is the
public key alone, and the public key in hex is the node's ID.

They are here, in the tree, on purpose. `garage.toml`'s `bootstrap_peers` names
these IDs, so a rebuild of the stack is the same four nodes and nothing has to
be regenerated or discovered. `up.sh` writes each one into its node's
`metadata_dir` as `node_key` and `node_key.pub` before Garage starts, which is
how Garage comes up with an identity it did not make.

Replacing a pair makes a new node: write both files, put the new ID in
`garage.toml`, and start again from an empty `.tmp/`.

A new pair can be made with openssl:

    openssl genpkey -algorithm ed25519 -out k.pem
    seed=$(openssl pkey -in k.pem -outform DER | tail -c 32 | xxd -p -c 32)
    pub=$(openssl pkey -in k.pem -pubout -outform DER | tail -c 32 | xxd -p -c 32)
    printf '%s%s\n' "$seed" "$pub" > nodeN.key && printf '%s\n' "$pub" > nodeN.pub
