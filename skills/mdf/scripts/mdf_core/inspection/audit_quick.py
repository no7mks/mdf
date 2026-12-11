"""fact audit 共用依赖范围与 quick 的机械结论。"""
def quick_exit_code(audit):
    # quick 没有 LLM 处置 warning；任何尚待裁定的机械问题都不能表示通过。
    return 2 if audit['findings'] or audit['warnings'] else 0
