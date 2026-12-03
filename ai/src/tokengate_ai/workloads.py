"""Synthetic demo workloads (PLAN section 7).

Every request is built from a seeded RNG, so a run is reproducible. Content is synthetic
and shaped to exercise one gateway lever per feature: repeated short prompts (response
cache), a large stable context (prompt caching), mixed difficulty (routing), long inputs
(effort) and hard reasoning (control group).
"""

from __future__ import annotations

import random
from dataclasses import dataclass, field
from typing import Any

# What an application would naturally request before Tokengate optimises it.
DEFAULT_MODEL = "claude-opus-5-5"


@dataclass(frozen=True)
class Call:
    """One Messages API call: feature header plus SDK keyword arguments."""

    feature: str
    params: dict[str, Any]
    stream: bool = False


_PRODUCTS = ["Router X", "Mesh Hub", "Cloud Vault", "Edge Cam", "Sync Drive"]
_PROBLEMS = [
    "I was charged twice for my subscription this month",
    "the app crashes when I upload a file larger than 2 GB",
    "please add dark mode to the dashboard",
    "I cannot reset my password, the email never arrives",
    "how do I export my data to CSV",
    "the invoice shows the wrong company address",
    "login fails with error 503 since this morning",
    "can you support single sign-on with Okta",
    "my account was locked after three attempts",
    "the mobile app drains the battery overnight",
    "refund request for an accidental annual upgrade",
    "the API returns 429 even at low traffic",
]
_LABELS = "billing, bug, feature_request, account, other"


def _ticket(rng: random.Random) -> str:
    # Zipf-like choice: a few tickets dominate, as in real support queues.
    idx = min(int(rng.paretovariate(1.2)) - 1, len(_PROBLEMS) - 1)
    product = _PRODUCTS[idx % len(_PRODUCTS)]
    return f"Product: {product}\nTicket: {_PROBLEMS[idx]}"


def _paragraphs(rng: random.Random, n: int, topic: str) -> str:
    verbs = ["configures", "routes", "encrypts", "replicates", "throttles", "audits", "caches"]
    nouns = ["traffic", "devices", "backups", "sessions", "firmware", "certificates", "logs"]
    out = []
    for i in range(n):
        sentences = [
            f"Section {i + 1}.{j + 1}: the {topic} {rng.choice(verbs)} {rng.choice(nouns)} "
            f"every {rng.randint(1, 60)} minutes when mode {rng.choice('ABCDE')} is enabled."
            for j in range(6)
        ]
        out.append(" ".join(sentences))
    return "\n\n".join(out)


# The RAG context is the same for every request in a run: a stable prefix to cache.
_RAG_DOC = _paragraphs(random.Random(7), 40, "Router X")
_RAG_QUESTIONS = [
    f"What does section {s}.{p} say about the update interval?" for s in range(1, 30) for p in (1, 3)
]

_CHAT_EASY = [
    "Hi, where can I download my invoice?",
    "What are your support hours?",
    "How do I change my email address?",
    "Is there a student discount?",
]
_CHAT_HARD = [
    "Why does my sync job deadlock when two devices upload at once? Debug the race condition.",
    "Explain the trade-off between your replication modes for a 3-region deployment.",
    "Our security team asks how key rotation interacts with offline devices. Walk me through it.",
]

_CODE = [
    "func transfer(a, b *Account, amt int) {\n\ta.balance -= amt\n\tb.balance += amt\n}",
    "def load(path):\n    data = open(path).read()\n    return eval(data)",
    "for i := 0; i <= len(xs); i++ {\n\ttotal += xs[i]\n}",
    "query = \"SELECT * FROM users WHERE name = '\" + name + \"'\"",
    "go func() { results = append(results, compute()) }()",
]


def ticket_classifier(rng: random.Random) -> Call:
    return Call(
        "ticket-classifier",
        {
            "model": DEFAULT_MODEL,
            "max_tokens": 16,
            "system": f"Classify the support ticket into exactly one label: {_LABELS}. "
            "Reply with the label only.",
            "messages": [{"role": "user", "content": _ticket(rng)}],
        },
    )


def rag_qa(rng: random.Random) -> Call:
    return Call(
        "rag-qa",
        {
            "model": DEFAULT_MODEL,
            "max_tokens": 400,
            "system": [
                {"type": "text", "text": "Answer only from the manual below. Cite sections."},
                {"type": "text", "text": _RAG_DOC},
            ],
            "messages": [{"role": "user", "content": rng.choice(_RAG_QUESTIONS)}],
        },
    )


def support_chat(rng: random.Random) -> Call:
    hard = rng.random() < 0.3
    turns = rng.randint(1, 4)
    messages: list[dict[str, Any]] = []
    for t in range(turns - 1):
        messages.append({"role": "user", "content": rng.choice(_CHAT_EASY)})
        messages.append({"role": "assistant", "content": f"(earlier answer {t + 1})"})
    messages.append(
        {"role": "user", "content": rng.choice(_CHAT_HARD if hard else _CHAT_EASY)}
    )
    return Call(
        "support-chat",
        {
            "model": DEFAULT_MODEL,
            "max_tokens": 1024,
            "system": "You are a concise, friendly support agent for Acme devices.",
            "messages": messages,
        },
        stream=rng.random() < 0.5,
    )


def summarizer(rng: random.Random) -> Call:
    article = _paragraphs(rng, rng.randint(15, 30), rng.choice(_PRODUCTS))
    return Call(
        "summarizer",
        {
            "model": DEFAULT_MODEL,
            "max_tokens": 600,
            "messages": [
                {"role": "user", "content": f"Summarize in five bullet points:\n\n{article}"}
            ],
        },
    )


def code_review(rng: random.Random) -> Call:
    snippet = "\n\n".join(rng.sample(_CODE, k=rng.randint(1, 3)))
    return Call(
        "code-review",
        {
            "model": DEFAULT_MODEL,
            "max_tokens": 1500,
            "messages": [
                {
                    "role": "user",
                    "content": "Review this code for bugs and security issues. Explain why "
                    f"each one matters:\n```\n{snippet}\n```",
                }
            ],
        },
        stream=rng.random() < 0.5,
    )


@dataclass(frozen=True)
class Mix:
    """Relative weights of each feature in the generated traffic."""

    weights: dict[str, float] = field(
        default_factory=lambda: {
            "ticket-classifier": 0.40,
            "rag-qa": 0.20,
            "support-chat": 0.20,
            "summarizer": 0.12,
            "code-review": 0.08,
        }
    )

    def pick(self, rng: random.Random) -> Call:
        names = list(self.weights)
        name = rng.choices(names, weights=[self.weights[n] for n in names])[0]
        return BUILDERS[name](rng)


def build_calls(n: int, seed: int, features: list[str] | None = None) -> list[Call]:
    """A reproducible sequence of n calls drawn from the mix (optionally some features)."""
    rng = random.Random(seed)
    mix = Mix()
    if features:
        mix = Mix({f: mix.weights[f] for f in features})
    return [mix.pick(rng) for _ in range(n)]


BUILDERS = {
    "ticket-classifier": ticket_classifier,
    "rag-qa": rag_qa,
    "support-chat": support_chat,
    "summarizer": summarizer,
    "code-review": code_review,
}
