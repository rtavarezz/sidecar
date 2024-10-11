# The Composable Sidecar

TODO
- [x] Registration Method for Rollups on SEQ. This includes fee registration
- [] Opt out of Epoch Method for Rollups
    - [x] Opt out on SEQ - Storage Part
    - [] Tracking of Epochs on Arcadia + Sidecar
    - [] Tracking of opt-outs on Arcadia when holding the auction
    - [x] Opt-out Action on SEQ 
- [] getBuilder Method for once a builder wins the slot
- [] getPayload repeatedly until Builder switches
- [] Fallback mechanism for local block production
- [] SEQ Tracking mechanism for epochs






Rollup Registration

- We store a namespace and a SEQ address for each rollup.

Epoch Schedule
- Every 12s it occurs. How do we determine which rollups are involved?
    - For a rollup to be opted out of the epoch they must have opted out ahead of time. 
    - The list of rollups to be excluded from the current rollup list should be modeled as a map of int64s representing Epochs(represents 6 SEQ blocks) to a list of bytes lists representing rollup namespaces.
        - x := make(map[int64][][]byte)
- The current SEQ leader during the last 2 seconds of the 12s auction chooses the winning bid from the Arcadia auction. 
    - The builder public key is recorded when they win the auction so that rollups do not accidentally accept a block from a different builder if their is a faulty Arcadia instance. 

How does a rollup pull back a block?
    - Builders get preconfs from Arcadia and the sidecar communicates with Arcadia to receive back rollup blocks which they can retrieve by inputing namespace and rollup block number similar to this: getBlock(namespace, rollupBlockNumber). 
    - The rollup then checks the public key of the current builder vs the builder who signed the rollup block to ensure they got a valid block.
