#!/usr/bin/env python3
"""Baseline: faithful pure-Python port of Tree-GRPO's TreeNode TREE ALGORITHM.

Source: AMAP-ML/Tree-GRPO search_r1/llm_agent/tree_node.py (Apache-2.0, read-only).
Only tensor fields (prompts/input_ids/responses/... and tensor_fn) are dropped —
they do not participate in Phase-0 topology operations. All tree methods
(add_child, get_subtree_nodes, get_expand_node, sample_leaf, _prune_subtree,
score backprop) are reproduced verbatim in algorithm logic so the A/B compares
like-for-like tree-state semantics.
"""

import math
import random
from typing import List, Optional


class TreeNode:
    def __init__(self, node_uid: str, parent_node: "Optional[TreeNode]" = None,
                 is_root: bool = False, is_active: bool = True, depth: int = 0,
                 is_leaf: bool = False, reward_mode: str = "base", margin: float = 0.1):
        self.node_uid = node_uid
        self.parent_node = parent_node
        self._child_node: List["TreeNode"] = []
        self.is_root = is_root
        self.is_active = is_active
        self.depth = depth
        self.is_leaf = is_leaf
        self.original_score = 0.0
        self.final_score = 0.0
        self.subtree_leaf_score = 0.0
        self.reward_mode = reward_mode
        self.margin = margin

    @property
    def child_node(self) -> List["TreeNode"]:
        return self._child_node

    def add_child(self, child_node: "TreeNode"):
        if child_node is self:
            raise ValueError("A node cannot be its own child")
        if child_node.node_uid == self.node_uid:
            raise ValueError("node_uid same!! A node cannot be its own child")
        self._child_node.append(child_node)

    def get_subtree_nodes(self) -> List["TreeNode"]:
        nodes: List["TreeNode"] = []
        nodes_to_visit = list(self.child_node)
        while nodes_to_visit:
            current_node = nodes_to_visit.pop(0)
            nodes.append(current_node)
            nodes_to_visit.extend(current_node.child_node)
        return nodes

    def get_subtree_leaves_num(self) -> int:
        num = 0
        nodes_to_visit = list(self.child_node)
        while nodes_to_visit:
            current_node = nodes_to_visit.pop(0)
            if current_node.is_leaf:
                num += 1
            nodes_to_visit.extend(current_node.child_node)
        return num

    def get_expand_node(self, n: int = 1, mode: str = "random") -> List["TreeNode"]:
        candidate_set = [self]
        for node in self.get_subtree_nodes():
            if not node.is_leaf:
                candidate_set.append(node)
        result = random.choices(candidate_set, k=n)
        assert len(result) == n
        return result

    def sample_leaf(self, n: int = 1) -> List["TreeNode"]:
        candidate_uid_set: List[str] = []
        for node in self.get_subtree_nodes():
            if node.is_leaf:
                candidate_uid_set.append(node.node_uid)
        assert len(candidate_uid_set) >= n, f"candidate_uid_set len={len(candidate_uid_set)} < n={n}"
        random.shuffle(candidate_uid_set)
        candidate_uid_set = candidate_uid_set[:n]
        self._prune_subtree(set(candidate_uid_set))
        result = []
        for node in self.get_subtree_nodes():
            if node.is_leaf:
                result.append(node)
        return result

    def set_leaf_original_score(self, score: float):
        self.original_score = score

    @staticmethod
    def dfs_subtree_leaf_score(tmp_node: "TreeNode") -> float:
        subtree_leaf_score = tmp_node.original_score
        for node in tmp_node.child_node:
            subtree_leaf_score += TreeNode.dfs_subtree_leaf_score(node)
        tmp_node.subtree_leaf_score = subtree_leaf_score
        return subtree_leaf_score

    def calculate_final_score_from_root(self):
        TreeNode.dfs_subtree_leaf_score(self)
        total_leaf_num = self.get_subtree_leaves_num()
        global_score_mean = self.subtree_leaf_score / total_leaf_num
        for node in self.get_subtree_nodes():
            curr_leaf_num = 1 if node.is_leaf else node.get_subtree_leaves_num()
            curr_score_mean = node.subtree_leaf_score / curr_leaf_num
            local_score = curr_score_mean - (
                node.parent_node.subtree_leaf_score / node.parent_node.get_subtree_leaves_num()
            ) if node.parent_node else 0.0
            diff_score = max(local_score - self.margin, 0.0)
            final_score = diff_score + curr_score_mean
            node.final_score = final_score / math.sqrt(curr_leaf_num)

    def _prune_subtree(self, candidate_uid_set: set) -> bool:
        surviving_children = []
        for child in self.child_node:
            if child._prune_subtree(candidate_uid_set):
                surviving_children.append(child)
        self._child_node = surviving_children
        return self.node_uid in candidate_uid_set or (len(self._child_node) > 0)

    def check_all_nodes_child(self):
        for node in self.get_subtree_nodes():
            uids = [c.node_uid for c in node.child_node]
            assert node.node_uid not in uids

    def topology_signature(self) -> str:
        """Canonical topology: (uid, parent_uid, is_leaf) for all nodes, sorted by uid."""
        nodes = [self] + self.get_subtree_nodes()
        rows = []
        for n in nodes:
            rows.append((n.node_uid, n.parent_node.node_uid if n.parent_node else "", n.is_leaf))
        return "|".join(f"{u}<{p}{'*' if lf else ''}" for u, p, lf in sorted(rows))
