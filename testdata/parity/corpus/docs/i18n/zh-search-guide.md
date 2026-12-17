---
title: 中文全文检索指南
summary: 基于 SQLite FTS5 与 trigram 分词器的中文全文检索与混合搜索说明。
tags: [search, i18n]
---
# 中文全文检索指南

本地数据库索引同时维护 unicode61 与 trigram 两个倒排索引，用于支持英文词元与中文全文检索。
对于长度小于三的中文词或接口缩写，系统会自动回退到精确子串匹配，以提升 SQLite 中文检索召回率。
